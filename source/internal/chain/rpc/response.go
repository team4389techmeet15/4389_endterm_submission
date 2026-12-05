package rpc

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
)

// decodeResponse strictly validates a single JSON-RPC 2.0 response envelope against wantID.
// Duplicate keys, unknown keys, trailing tokens, missing or mismatched IDs, and ambiguous
// result+error payloads are rejected. Untrusted error messages are discarded into RemoteError{Code},
// which keeps only the hex revert data of a failed call.
func decodeResponse(data []byte, wantID uint64) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	id, res, remErr, err := decodeResponseObject(decoder)
	if err != nil {
		return nil, ErrResponse
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrResponse
	}
	if id != wantID {
		return nil, ErrResponse
	}
	if remErr != nil {
		return nil, remErr
	}
	return res, nil
}

// decodeBatchResponse strictly validates a JSON-RPC 2.0 batch response array against wantIDs.
// Responses may arrive in any order, but must form an exact 1-to-1 match with wantIDs with
// zero duplicate IDs, missing IDs, duplicate keys, unknown keys, or trailing tokens.
func decodeBatchResponse(data []byte, wantIDs []uint64) ([]BatchResult, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('[') {
		return nil, ErrResponse
	}

	indexByID := make(map[uint64]int, len(wantIDs))
	for i, id := range wantIDs {
		indexByID[id] = i
	}
	seen := make([]bool, len(wantIDs))
	results := make([]BatchResult, len(wantIDs))

	for decoder.More() {
		id, res, remErr, err := decodeResponseObject(decoder)
		if err != nil {
			return nil, ErrResponse
		}
		idx, ok := indexByID[id]
		if !ok || seen[idx] {
			return nil, ErrResponse
		}
		seen[idx] = true
		if remErr != nil {
			results[idx] = BatchResult{Err: remErr}
		} else {
			results[idx] = BatchResult{Result: res}
		}
	}

	closing, err := decoder.Token()
	if err != nil || closing != json.Delim(']') {
		return nil, ErrResponse
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrResponse
	}
	for _, ok := range seen {
		if !ok {
			return nil, ErrResponse
		}
	}
	return results, nil
}

// isBatchRefusalObject reports whether data is a well-formed JSON-RPC error
// object returned in place of a batch array (for example, -32600 when a
// provider disables JSON-RPC batch arrays).
func isBatchRefusalObject(data []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return false
	}
	fields := make(map[string]json.RawMessage, 4)
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		_, dup := fields[name]
		if err != nil || !ok || dup {
			return false
		}
		if name != "jsonrpc" && name != "id" && name != "error" {
			return false
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return false
		}
		fields[name] = raw
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	rawErr, hasErr := fields["error"]
	if !hasErr {
		return false
	}
	_, err = decodeRemoteError(rawErr)
	return err == nil
}

func decodeResponseObject(decoder *json.Decoder) (uint64, json.RawMessage, *RemoteError, error) {
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return 0, nil, nil, ErrResponse
	}
	fields := make(map[string]json.RawMessage, 4)
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		_, dup := fields[name]
		if err != nil || !ok || dup {
			return 0, nil, nil, ErrResponse
		}
		if name != "jsonrpc" && name != "id" && name != "result" && name != "error" {
			return 0, nil, nil, ErrResponse
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return 0, nil, nil, ErrResponse
		}
		fields[name] = raw
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return 0, nil, nil, ErrResponse
	}

	rawVersion, hasVersion := fields["jsonrpc"]
	rawID, hasID := fields["id"]
	if !hasVersion || !hasID {
		return 0, nil, nil, ErrResponse
	}
	var version string
	var id uint64
	if json.Unmarshal(rawVersion, &version) != nil || version != "2.0" ||
		json.Unmarshal(rawID, &id) != nil {
		return 0, nil, nil, ErrResponse
	}

	result, hasResult := fields["result"]
	remote, hasError := fields["error"]
	if hasResult == hasError {
		return 0, nil, nil, ErrResponse
	}
	if hasError {
		remErr, err := decodeRemoteError(remote)
		if err != nil {
			return 0, nil, nil, ErrResponse
		}
		return id, nil, remErr, nil
	}
	return id, append(json.RawMessage(nil), result...), nil, nil
}

// decodeRemoteError strictly parses a JSON-RPC error object into RemoteError{Code},
// rejecting duplicate keys and discarding untrusted message and data fields.
func decodeRemoteError(raw json.RawMessage) (*RemoteError, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, ErrResponse
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	opening, err := dec.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, ErrResponse
	}
	seen := make(map[string]bool, 3)
	var code *int
	var data []byte
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return nil, ErrResponse
		}
		seen[name] = true
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, ErrResponse
		}
		if name == "code" {
			var c int
			if json.Unmarshal(val, &c) != nil {
				return nil, ErrResponse
			}
			code = &c
		}
		if name == "data" {
			data = revertData(val)
		}
	}
	closing, err := dec.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, ErrResponse
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrResponse
	}
	if code == nil {
		return nil, ErrResponse
	}
	rem := &RemoteError{Code: *code}
	if rem.Code == revertCode || rem.Code == revertCodeAlt {
		rem.Data = data
	}
	return rem, nil
}

// Revert errors: geth answers a reverted eth_call with code 3, and some nodes with -32000.
const (
	revertCode    = 3
	revertCodeAlt = -32000
	// maxRevertData bounds the revert data kept from an error object.
	maxRevertData = 4096
)

// revertData decodes an error object's data member when it is a 0x-prefixed hex string of
// at most maxRevertData bytes. Any other form is dropped, as the message is.
func revertData(raw json.RawMessage) []byte {
	var text string
	if json.Unmarshal(raw, &text) != nil || len(text) < 2 || len(text) > 2+2*maxRevertData || text[:2] != "0x" || len(text)%2 != 0 {
		return nil
	}
	out, err := hex.DecodeString(text[2:])
	if err != nil {
		return nil
	}
	return out
}

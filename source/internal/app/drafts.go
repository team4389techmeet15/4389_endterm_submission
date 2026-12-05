package app

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
)

const draftTTL = 10 * time.Minute

type secretDraftKind string

const (
	secretKindModelAPIKey  secretDraftKind = "model_api_key"
	secretKindModelBaseURL secretDraftKind = "model_base_url"
	secretKindRPCURL       secretDraftKind = "rpc_url"
	secretKindForkSource   secretDraftKind = "fork_source_url"
)

type capturedSecretDraft struct {
	id           string
	kind         secretDraftKind
	secret       *secrets.Secret
	safeOrigin   string
	canonicalURL string
	class        egress.DestinationClass
	expiresAt    time.Time
}

// testedDraft records that a candidate passed Probe or Test. The revision hashes every
// candidate field and secret draft ID, so it is the only binding activation needs.
type testedDraft struct {
	revision   string
	completion bool // model drafts: a synthetic completion passed, not only a probe
	expiresAt  time.Time
}

func newOpaqueID(prefix string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

// computeDestinationFingerprint computes the DA-11 hex SHA-256 of length-prefixed
// (adapter, canonical_base_url, model_id) strictly excluding credentials.
func computeDestinationFingerprint(adapter, canonicalBaseURL, modelID string) string {
	material := fmt.Sprintf("%d:%s|%d:%s|%d:%s",
		len(adapter), adapter,
		len(canonicalBaseURL), canonicalBaseURL,
		len(modelID), modelID,
	)
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])
}

func computeModelDraftRevision(
	connectionID, preset, canonicalBaseURL, modelID, authKind, apiKeySecretDraftID, urlSecretDraftID string,
) string {
	parts := []string{connectionID, preset, canonicalBaseURL, modelID, authKind, apiKeySecretDraftID, urlSecretDraftID}
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func computeRPCDraftRevision(profileID string, chainID core.ChainID, rpcURLSecretDraftID string) string {
	material := fmt.Sprintf("%d:%s|%d|%d:%s", len(profileID), profileID, uint64(chainID), len(rpcURLSecretDraftID), rpcURLSecretDraftID)
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])[:32]
}

// purgeExpiredDraftsLocked zeroes and deletes expired in-memory secrets and drafts.
// Caller must hold a.draftMu.
func (a *API) purgeExpiredDraftsLocked(now time.Time) {
	for id, sd := range a.secretDrafts {
		if now.After(sd.expiresAt) {
			if sd.secret != nil {
				sd.secret.Zero()
			}
			delete(a.secretDrafts, id)
		}
	}
	for _, drafts := range []map[string]testedDraft{a.modelDrafts, a.rpcDrafts} {
		for id, d := range drafts {
			if now.After(d.expiresAt) {
				delete(drafts, id)
			}
		}
	}
}

// recordTestedDraft stores a tested revision under requestedID when Go issued that ID before,
// or under a fresh ID otherwise, so the WebView can never choose a draft ID.
func (a *API) recordTestedDraft(drafts map[string]testedDraft, prefix, requestedID, revision string, completion bool) (string, time.Time, error) {
	now := a.clock()
	exp := now.Add(draftTTL)
	a.draftMu.Lock()
	defer a.draftMu.Unlock()
	a.purgeExpiredDraftsLocked(now)
	id := strings.TrimSpace(requestedID)
	prev, issued := drafts[id]
	if !issued {
		var err error
		if id, err = newOpaqueID(prefix); err != nil {
			return "", time.Time{}, err
		}
	}
	// A probe of the same candidate does not undo a completion test it already passed, and it
	// does not extend it either: the completion result keeps its own expiry (DA-06).
	if issued && prev.revision == revision && prev.completion && !completion {
		completion = true
		exp = prev.expiresAt
	}
	drafts[id] = testedDraft{revision: revision, completion: completion, expiresAt: exp}
	return id, exp, nil
}

// testedDraftLiveLocked reports whether id holds an unexpired test of revision.
// Caller must hold a.draftMu and have purged expired drafts.
func testedDraftLiveLocked(drafts map[string]testedDraft, id, revision string, needCompletion bool) bool {
	d, ok := drafts[id]
	return ok && d.revision == revision && (d.completion || !needCompletion)
}

// secretDraftLiveLocked reports whether an empty id or an unexpired captured secret of kind.
// Caller must hold a.draftMu and have purged expired drafts.
func (a *API) secretDraftLiveLocked(id string, kind secretDraftKind) bool {
	if id == "" {
		return true
	}
	sd, ok := a.secretDrafts[id]
	return ok && sd.kind == kind
}

func (a *API) zeroAllDrafts() {
	a.draftMu.Lock()
	defer a.draftMu.Unlock()
	for id, sd := range a.secretDrafts {
		if sd.secret != nil {
			sd.secret.Zero()
		}
		delete(a.secretDrafts, id)
	}
	clear(a.modelDrafts)
	clear(a.rpcDrafts)
}

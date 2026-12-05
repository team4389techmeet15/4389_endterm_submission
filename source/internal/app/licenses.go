package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"regexp"
	"strings"
)

// The license notices of the bundled components (design section 11.3).
// scripts/collect-licenses.py writes licenses/index.json into the app's
// Resources folder at build time. Each entry lists its notice files as paths
// relative to that folder: the copies in licenses/, and the notices that the
// detector already holds in place.

const (
	licenseIndexPath = "licenses/index.json"
	// maxLicenseText bounds one notice, so a broken index cannot make the app
	// read an unbounded amount of text.
	maxLicenseText = 8 << 20
)

var licenseID = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

var errLicensesUnavailable = NewError("licenses_unavailable", "This copy of Access Layer has no license notices.")

// LicenseNotice is one bundled component.
type LicenseNotice struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	License string `json:"license"`
}

type licenseEntry struct {
	LicenseNotice
	Files []string `json:"files"`
}

// GetLicenseNoticesRequest has no fields.
type GetLicenseNoticesRequest struct{}

// GetLicenseNoticesResponse lists every bundled component.
type GetLicenseNoticesResponse struct {
	Notices []LicenseNotice `json:"notices"`
}

// GetLicenseNoticeRequest names one component by its ID.
type GetLicenseNoticeRequest struct {
	ID string `json:"id"`
}

// GetLicenseNoticeResponse is the plain text of one component's notices:
// each file's path, a blank line and its text.
type GetLicenseNoticeResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Text string `json:"text"`
}

// licenseIndex reads the index. It refuses the whole index when an entry
// names a file outside licenses/ and detector/.
func (a *API) licenseIndex() ([]licenseEntry, error) {
	if a.licenses == nil {
		return nil, errLicensesUnavailable
	}
	raw, err := fs.ReadFile(a.licenses, licenseIndexPath)
	if err != nil {
		return nil, errLicensesUnavailable
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var entries []licenseEntry
	if err := dec.Decode(&entries); err != nil {
		return nil, errLicensesUnavailable
	}
	for _, e := range entries {
		if !licenseID.MatchString(e.ID) || strings.Contains(e.ID, "..") || len(e.Files) == 0 {
			return nil, errLicensesUnavailable
		}
		for _, f := range e.Files {
			if !fs.ValidPath(f) || !(strings.HasPrefix(f, "licenses/") || strings.HasPrefix(f, "detector/")) {
				return nil, errLicensesUnavailable
			}
		}
	}
	return entries, nil
}

// GetLicenseNotices lists the bundled components and their licenses.
func (a *API) GetLicenseNotices(_ context.Context, _ GetLicenseNoticesRequest) (GetLicenseNoticesResponse, error) {
	entries, err := a.licenseIndex()
	if err != nil {
		return GetLicenseNoticesResponse{}, err
	}
	out := make([]LicenseNotice, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.LicenseNotice)
	}
	return GetLicenseNoticesResponse{Notices: out}, nil
}

// readLicenseFile reads one notice file, and refuses it after limit+1 bytes
// instead of reading the rest.
func (a *API) readLicenseFile(name string, limit int) ([]byte, error) {
	f, err := a.licenses.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	text, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(text) > limit {
		return nil, errLicensesUnavailable
	}
	return text, nil
}

// GetLicenseNotice returns the plain text of one component's notices. An ID
// is a name from the index, never a path.
func (a *API) GetLicenseNotice(_ context.Context, req GetLicenseNoticeRequest) (GetLicenseNoticeResponse, error) {
	if !licenseID.MatchString(req.ID) || strings.Contains(req.ID, "..") {
		return GetLicenseNoticeResponse{}, NewError("invalid_params", "Choose a license notice from the list.")
	}
	entries, err := a.licenseIndex()
	if err != nil {
		return GetLicenseNoticeResponse{}, err
	}
	for _, e := range entries {
		if e.ID != req.ID {
			continue
		}
		var b strings.Builder
		for i, f := range e.Files {
			text, err := a.readLicenseFile(f, maxLicenseText-b.Len())
			if err != nil {
				return GetLicenseNoticeResponse{}, errLicensesUnavailable
			}
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(f + "\n\n")
			b.Write(text)
		}
		return GetLicenseNoticeResponse{ID: e.ID, Name: e.Name, Text: b.String()}, nil
	}
	return GetLicenseNoticeResponse{}, NewError("not_found", "No license notice has that name.")
}

package app

import (
	"context"
	"errors"

	"accesslayer/internal/store"
)

// GetUIPreferences returns the saved theme and last view, or the defaults.
func (a *API) GetUIPreferences(ctx context.Context, _ GetUIPreferencesRequest) (UIPreferences, error) {
	if err := a.requireStore(); err != nil {
		return UIPreferences{}, err
	}
	p, err := a.store.GetUIPreferences(ctx)
	if err != nil {
		return UIPreferences{}, err
	}
	return UIPreferences{Theme: p.Theme, LastView: p.LastView}, nil
}

// SetUIPreferences saves the theme and last view; a value outside the closed lists is refused.
func (a *API) SetUIPreferences(ctx context.Context, req UIPreferences) (UIPreferences, error) {
	if err := a.requireStore(); err != nil {
		return UIPreferences{}, err
	}
	err := a.store.SetUIPreferences(ctx, store.UIPreferences{Theme: req.Theme, LastView: req.LastView}, a.clock().UnixMilli())
	if errors.Is(err, store.ErrInvalidUIPreference) {
		return UIPreferences{}, NewError("invalid_ui_preference", "Choose a theme and view from the lists.")
	}
	if err != nil {
		return UIPreferences{}, err
	}
	return req, nil
}

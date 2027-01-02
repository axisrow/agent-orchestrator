package harnessendpoint

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// Catalog errors never carry upstream bodies, request headers or transport errors.
var (
	ErrKeyRejected      = errors.New("the provider rejected the API key")
	ErrListingForbidden = errors.New("the provider forbids listing models. Enter IDs manually")
	ErrNoModelListing   = errors.New("the endpoint has no model catalog. Enter IDs manually")
	ErrListingFailed    = errors.New("could not load the provider model catalog")
)

// ListModels is an explicit, read-only discovery action. Neither saving a
// manual list nor opening the account page sends anything to a provider.
func (s *Store) ListModels(ctx context.Context, agent string, in Input) ([]string, error) {
	spec, ok := Lookup(agent)
	if !ok {
		return nil, ErrUnsupported
	}
	if s == nil {
		return nil, ErrUnavailable
	}
	if spec.ModelsPath == "" {
		return nil, ErrNoModelListing
	}
	mode, err := storageMode(in.StorageMode)
	if err != nil {
		return nil, err
	}
	p, err := normalizeTarget(spec, in.Profile)
	if err != nil {
		return nil, err
	}
	key := in.APIKey
	if key == "" {
		s.mu.Lock()
		saved, found, loadErr := s.load(spec)
		if loadErr != nil || !found || !sameOrigin(saved.BaseURL, p.BaseURL) {
			s.mu.Unlock()
			if loadErr != nil {
				return nil, loadErr
			}
			return nil, errKeyForNewOrigin()
		}
		if saved.CredentialMode != mode {
			s.mu.Unlock()
			return nil, &ValidationError{"Enter an API key to preview the catalog."}
		}
		switch saved.CredentialMode {
		case CredentialModeHostEnv:
			s.mu.Unlock()
			return nil, &ValidationError{"Enter an API key to preview the catalog."}
		case CredentialModeSession:
			key = s.session[bindingKey(saved)]
			s.mu.Unlock()
			if !validKey(key) {
				return nil, ErrCredentialMissing
			}
		default:
			key, err = s.get(saved.service(), saved.CredentialID)
			s.mu.Unlock()
		}
	}
	if err != nil || !validKey(key) {
		return nil, ErrCredential
	}
	if strings.Contains(p.BaseURL, key) {
		return nil, &ValidationError{"Keep credentials out of URLs."}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.BaseURL+spec.ModelsPath, http.NoBody)
	if err != nil {
		return nil, ErrListingFailed
	}
	req.Header.Set("Accept", "application/json")
	for header, value := range spec.ModelsHeaders {
		req.Header.Set(header, value)
	}
	if p.AuthStyle == AuthAPIKey {
		req.Header.Set("x-api-key", key)
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := http.Client{}
	if s.client != nil {
		client.Transport = s.client.Transport
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, ErrListingFailed
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return nil, ErrKeyRejected
	case http.StatusForbidden:
		return nil, ErrListingForbidden
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil, ErrNoModelListing
	default:
		return nil, ErrListingFailed
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err != nil || len(body) > limit || json.Unmarshal(body, &listing) != nil || listing.Data == nil {
		return nil, ErrListingFailed
	}
	ids := make([]string, 0, len(listing.Data))
	for _, model := range listing.Data {
		if strings.Contains(model.ID, key) {
			return nil, ErrListingFailed
		}
		ids = append(ids, model.ID)
	}
	ids, err = normalizeModels(spec, ids)
	if err != nil {
		return nil, ErrListingFailed
	}
	return ids, nil
}

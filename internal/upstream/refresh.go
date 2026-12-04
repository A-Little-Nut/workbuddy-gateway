package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
)

const (
	refreshIOTimeout  = 30 * time.Second
	refreshExpiresMax = 10 * 365 * 24 * time.Hour
	refreshEndpoint   = "/v2/plugin/auth/token/refresh"
)

// RefreshToken rotates the access token. The account is updated in place; the
// caller decides whether to persist it.
func (c *Client) RefreshToken(a *auth.Account) error {
	if strings.TrimSpace(a.RefreshTokenValue()) == "" {
		return errors.New("no refreshToken")
	}
	ctx, cancel := context.WithTimeout(context.Background(), refreshIOTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.chatBase(a)+refreshEndpoint, nil)
	if err != nil {
		return err
	}
	snap := a.Snapshot()
	c.RefreshHeaders(req, snap)
	data, err := c.doRequest(snap, req)
	if err != nil {
		return err
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(data, &tok); err != nil || tok.AccessToken == "" {
		return fmt.Errorf("refresh_failed: no accessToken in response — re-login required")
	}
	// A missing or absurd expiresIn keeps the old expiry: trusting it would make
	// the account look valid forever and never refresh again.
	var expiresAt int64
	if tok.ExpiresIn > 0 && time.Duration(tok.ExpiresIn)*time.Second < refreshExpiresMax {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	// Write-back guard: compare and write under the account lock, so two
	// concurrent refreshes cannot both observe "unchanged" and overwrite each
	// other. Either token changing means another rotation already landed.
	a.ApplyRefreshIfUnchanged(snap.AccessToken, snap.RefreshToken, tok.AccessToken, tok.RefreshToken, tok.Domain, expiresAt)
	return nil
}

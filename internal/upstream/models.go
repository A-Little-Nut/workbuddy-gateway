package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/logfmt"
)

// Model catalogue endpoints. CN keeps the console path it has always used;
// global serves the same shape from /v2.
const (
	cnModelsPath     = "/console/enterprises/personal/models"
	globalModelsPath = "/v2/enterprises/personal/models"
)

// ModelInfo is one catalogue entry.
type ModelInfo struct {
	ID             string
	Name           string
	ContextWindow  int64
	MaxTokens      int64
	Efforts        []string
	DefaultEffort  string
	SupportsImages bool
	Description    string
	Credits        string
	Tags           []string
}

type dynModelEntry struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"descriptionZh"`
	Credits         string   `json:"credits"`
	Tags            []string `json:"tags"`
	MaxInputTokens  int64    `json:"maxInputTokens"`
	MaxOutputTokens int64    `json:"maxOutputTokens"`
	Disabled        bool     `json:"disabled"`
	SupportsImages  bool     `json:"supportsImages"`
	Reasoning       struct {
		Effort           string   `json:"effort"`
		DefaultEffort    string   `json:"defaultEffort"`
		SupportedEfforts []string `json:"supportedEfforts"`
	} `json:"reasoning"`
}

func (m dynModelEntry) info() ModelInfo {
	efforts := m.Reasoning.SupportedEfforts
	if len(efforts) == 0 && strings.TrimSpace(m.Reasoning.Effort) != "" {
		// Some catalogues advertise a single level instead of a list.
		efforts = []string{strings.TrimSpace(m.Reasoning.Effort)}
	}
	return ModelInfo{
		ID: m.ID, Name: m.Name,
		ContextWindow: m.MaxInputTokens, MaxTokens: m.MaxOutputTokens,
		Efforts: efforts, DefaultEffort: m.Reasoning.DefaultEffort,
		SupportsImages: m.SupportsImages, Description: m.Description,
		Credits: m.Credits, Tags: m.Tags,
	}
}

func (c *Client) modelsPath(a *auth.Account) string {
	if c.globalOn(a) {
		return globalModelsPath
	}
	return cnModelsPath
}

// FetchModels reads the account's model catalogue.
//
// Two endpoints are probed: /v3/config is the authoritative catalogue the v3
// client uses, and the enterprise endpoint fills the gaps. Each is allowed to
// fail on its own — a /v3 rejection must not blank the list, and vice versa.
func (c *Client) FetchModels(a *auth.Account) ([]ModelInfo, error) {
	v3, v3Err := c.fetchV3Models(a)
	ent, entErr := c.fetchEnterpriseModels(a)
	if v3Err != nil && entErr != nil {
		return nil, entErr
	}
	if v3Err != nil {
		log.Printf("WARN: [upstream] v3/config probe failed, using the enterprise catalogue: %v", v3Err)
	}
	if entErr != nil {
		log.Printf("WARN: [upstream] enterprise catalogue failed, using v3/config: %v", entErr)
	}
	out := mergeModels(v3, ent)
	if len(out) == 0 {
		return nil, fmt.Errorf("models api returned empty list")
	}
	levels := make(map[string][]string, len(out))
	defaults := make(map[string]string, len(out))
	for _, m := range out {
		if len(m.Efforts) > 0 {
			levels[m.ID] = m.Efforts
		}
		if m.DefaultEffort != "" {
			defaults[m.ID] = m.DefaultEffort
		}
	}
	if len(levels) > 0 || len(defaults) > 0 {
		c.storeEfforts(a.Realm(), levels, defaults)
	}
	return out, nil
}

// mergeModels keeps v3 entries and fills in ids only the enterprise endpoint
// knows, preserving order.
func mergeModels(primary, secondary []ModelInfo) []ModelInfo {
	seen := make(map[string]bool, len(primary)+len(secondary))
	out := make([]ModelInfo, 0, len(primary)+len(secondary))
	for _, list := range [][]ModelInfo{primary, secondary} {
		for _, m := range list {
			if m.ID == "" || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	return out
}

// fetchV3Models reads /v3/config. Its UA gate only accepts the three-segment
// CLI UA, so the desktop UA is overridden unless the operator set one.
func (c *Client) fetchV3Models(a *auth.Account) ([]ModelInfo, error) {
	return c.fetchV3ModelsCtx(context.Background(), a)
}

func (c *Client) fetchV3ModelsCtx(ctx context.Context, a *auth.Account) ([]ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.chatBase(a)+"/v3/config", nil)
	if err != nil {
		return nil, err
	}
	c.CommonHeaders(req, a)
	if c.UserAgent == "" {
		req.Header.Set("User-Agent", c.legacyCLIUA(a))
	}
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	raw, err := c.doRaw(req)
	if err != nil {
		return nil, err
	}
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("v3 config parse: %w", err)
	}
	if env.Code != 0 {
		return nil, fmt.Errorf("v3 config code=%d", env.Code)
	}
	trimmed := strings.TrimSpace(string(env.Data))
	out := make([]ModelInfo, 0, 32)
	if strings.HasPrefix(trimmed, "[") {
		// Narrow form: data is a plain list of ids, with no metadata at all.
		var ids []string
		if err := json.Unmarshal(env.Data, &ids); err != nil {
			return nil, fmt.Errorf("v3 config parse (narrow): %w", err)
		}
		for _, id := range ids {
			if id = strings.TrimSpace(id); id != "" && !nonChatModel(id, 0, nil) {
				out = append(out, ModelInfo{ID: id})
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("v3 config empty list")
		}
		return out, nil
	}
	var obj struct {
		Models []dynModelEntry `json:"models"`
	}
	if err := json.Unmarshal(env.Data, &obj); err != nil {
		return nil, fmt.Errorf("v3 config parse: %w", err)
	}
	for _, m := range obj.Models {
		// Some catalogues omit id and only carry name.
		id := m.ID
		if id == "" {
			id = m.Name
		}
		if id == "" || m.Disabled || nonChatModel(id, m.MaxOutputTokens, m.Tags) {
			continue
		}
		mi := m.info()
		mi.ID = id
		out = append(out, mi)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("v3 config empty list")
	}
	return out, nil
}

// doRaw performs a GET and returns the body, mapping non-200 to an error.
func (c *Client) doRaw(req *http.Request) ([]byte, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, logfmt.Truncate(string(raw), 120))
	}
	return raw, nil
}

// fetchEnterpriseModels is the strict catalogue form used by FetchModels: an
// account whose catalogue exposes nothing is an error there, because the caller
// asked for a list. The matrix uses enterpriseModelsCtx, where empty is data.
func (c *Client) fetchEnterpriseModels(a *auth.Account) ([]ModelInfo, error) {
	out, err := c.enterpriseModelsCtx(context.Background(), a)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models api returned empty list")
	}
	return out, nil
}

// enterpriseModelsCtx reads the console catalogue and keeps only what the "cli"
// agent exposes. It reuses doRaw, so status handling and the body cap stay in
// one place. An empty result is not an error here: callers decide what a
// catalogue without models means.
func (c *Client) enterpriseModelsCtx(ctx context.Context, a *auth.Account) ([]ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.chatBase(a)+c.modelsPath(a), nil)
	if err != nil {
		return nil, err
	}
	c.CommonHeaders(req, a)
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	raw, err := c.doRaw(req)
	if err != nil {
		return nil, err
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			Models []dynModelEntry `json:"models"`
			Agents []struct {
				Name   string   `json:"name"`
				Models []string `json:"models"`
			} `json:"agents"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("models parse: %w", err)
	}
	if env.Code != 0 {
		return nil, fmt.Errorf("models api code=%d", env.Code)
	}
	var cliIDs []string
	for _, ag := range env.Data.Agents {
		if ag.Name == "cli" {
			cliIDs = ag.Models
			break
		}
	}
	if len(cliIDs) == 0 {
		return nil, nil
	}
	byID := make(map[string]dynModelEntry, len(env.Data.Models))
	for _, m := range env.Data.Models {
		if nonChatModel(m.ID, m.MaxOutputTokens, m.Tags) {
			continue
		}
		byID[m.ID] = m
	}
	out := make([]ModelInfo, 0, len(cliIDs))
	for _, id := range cliIDs {
		m, ok := byID[id]
		if !ok || m.Disabled {
			continue
		}
		out = append(out, m.info())
	}
	return out, nil
}

// nonChatModel filters entries this gateway cannot serve: embedding/completion
// helpers, tiny-output models and image generation.
func nonChatModel(id string, maxOutputTokens int64, tags []string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, p := range [...]string{"nes-", "completion-", "codewise-"} {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	if maxOutputTokens > 0 && maxOutputTokens <= 256 {
		return true
	}
	for _, t := range tags {
		if t == "text-to-image" {
			return true
		}
	}
	return false
}

// storeEfforts records the level each model accepts, keeping realms apart so a
// CN probe cannot pollute the global catalogue.
func (c *Client) storeEfforts(realm string, efforts map[string][]string, defaults map[string]string) {
	c.effortsMu.Lock()
	defer c.effortsMu.Unlock()
	if c.efforts == nil {
		c.efforts = map[string]map[string][]string{}
		c.defaultEfforts = map[string]map[string]string{}
	}
	perModel, ok := c.efforts[realm]
	if !ok {
		perModel = map[string][]string{}
		c.efforts[realm] = perModel
	}
	perDefault, ok := c.defaultEfforts[realm]
	if !ok {
		perDefault = map[string]string{}
		c.defaultEfforts[realm] = perDefault
	}
	for id, levels := range efforts {
		perModel[id] = levels
	}
	for id, level := range defaults {
		perDefault[id] = level
	}
}

// effortsSnapshot returns copies, so the request path never holds the lock
// while the catalogue refresh writes.
func (c *Client) effortsSnapshot(realm string) (map[string][]string, map[string]string) {
	c.effortsMu.RLock()
	defer c.effortsMu.RUnlock()
	src := c.efforts[realm]
	dst := make(map[string][]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	srcDefault := c.defaultEfforts[realm]
	dstDefault := make(map[string]string, len(srcDefault))
	for k, v := range srcDefault {
		dstDefault[k] = v
	}
	return dst, dstDefault
}

package upstream

import (
	"encoding/json"
	"fmt"
	"io"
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
		DefaultEffort    string   `json:"defaultEffort"`
		SupportedEfforts []string `json:"supportedEfforts"`
	} `json:"reasoning"`
}

func (m dynModelEntry) info() ModelInfo {
	return ModelInfo{
		ID: m.ID, Name: m.Name,
		ContextWindow: m.MaxInputTokens, MaxTokens: m.MaxOutputTokens,
		Efforts: m.Reasoning.SupportedEfforts, DefaultEffort: m.Reasoning.DefaultEffort,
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
// Only the models the "cli" agent exposes are returned: the catalogue carries
// embedding, completion and image models that this gateway cannot route, and
// picking one fails upstream with 11102.
func (c *Client) FetchModels(a *auth.Account) ([]ModelInfo, error) {
	url := c.chatBase(a) + c.modelsPath(a)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	c.CommonHeaders(req, a)
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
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
		return nil, fmt.Errorf("models api status %d: %s", resp.StatusCode, logfmt.Truncate(string(raw), 120))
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
		return nil, fmt.Errorf("no cli agent models found")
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
	if len(out) == 0 {
		return nil, fmt.Errorf("models api returned empty list")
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

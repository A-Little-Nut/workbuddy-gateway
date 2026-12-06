package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/logfmt"
)

// Billing endpoints. Global serves them without the /v2 prefix and falls back to
// the prefixed form on 404; CN only has the prefixed form.
const (
	billingMeterPath   = "/billing/meter/get-user-resource"
	dailyCheckinPath   = "/billing/meter/daily-checkin"
	billingMeterPathV2 = "/v2/billing/meter/get-user-resource"
	dailyCheckinPathV2 = "/v2/billing/meter/daily-checkin"
)

func (c *Client) billingBase(a *auth.Account) string {
	if c.globalOn(a) {
		if c.BillingBaseGlobal != "" {
			return c.BillingBaseGlobal
		}
		return "https://www.workbuddy.ai"
	}
	if c.BillingBaseCN != "" {
		return c.BillingBaseCN
	}
	return "https://www.codebuddy.cn"
}

func (c *Client) billingMeterPaths(a *auth.Account) []string {
	if c.globalOn(a) {
		return []string{billingMeterPath, billingMeterPathV2}
	}
	return []string{billingMeterPathV2}
}

func (c *Client) checkinMeterPaths(a *auth.Account) []string {
	if c.globalOn(a) {
		return []string{dailyCheckinPath, dailyCheckinPathV2}
	}
	return []string{dailyCheckinPathV2}
}

// doJSON posts a request and unwraps the {code,msg,data} envelope.
func (c *Client) doJSON(a *auth.Account, method, path string, body any) (json.RawMessage, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.billingBase(a)+path, reader)
	if err != nil {
		return nil, err
	}
	c.BillingHeaders(req, a)
	return c.doRequest(a, req)
}

// doRequest sends an already-built request and unwraps the envelope.
func (c *Client) doRequest(a *auth.Account, req *http.Request) (json.RawMessage, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw))
		ue := &Error{Kind: kind, Status: resp.StatusCode, Msg: logfmt.Truncate(string(raw), 200)}
		if d, ok := ParseRetryAfter(resp.Header); ok {
			ue.RetryAfter = d
		}
		return nil, ue
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse failed: %w (body: %s)", err, logfmt.Truncate(string(raw), 120))
	}
	if env.Code != 0 {
		kind := Classify(resp.StatusCode, env.Msg)
		if kind == ErrNone {
			kind = ErrClient
		}
		return nil, &Error{Kind: kind, Status: resp.StatusCode,
			Msg: fmt.Sprintf("code=%d msg=%s", env.Code, logfmt.Truncate(env.Msg, 160))}
	}
	return env.Data, nil
}

// billingMeterJSON walks the path candidates, moving on only on 404 so that a
// real error is not masked by a second attempt.
func (c *Client) billingMeterJSON(a *auth.Account, paths []string, method string, body any) (json.RawMessage, error) {
	var lastErr error
	for _, p := range paths {
		data, err := c.doJSON(a, method, p, body)
		if err == nil {
			return data, nil
		}
		lastErr = err
		var ue *Error
		if !errors.As(err, &ue) || ue.Status != http.StatusNotFound {
			return nil, err
		}
	}
	return nil, lastErr
}

type userResourceResp struct {
	Response struct {
		Data struct {
			TotalDosage int64 `json:"TotalDosage"`
			Accounts    []struct {
				PackageName         string `json:"PackageName"`
				CycleEndTime        string `json:"CycleEndTime"`
				CapacitySize        int64  `json:"CapacitySize"`
				CapacityRemain      int64  `json:"CapacityRemain"`
				CapacityUsed        int64  `json:"CapacityUsed"`
				CycleCapacitySize   int64  `json:"CycleCapacitySize"`
				CycleCapacityRemain int64  `json:"CycleCapacityRemain"`
				CycleCapacityUsed   int64  `json:"CycleCapacityUsed"`
			} `json:"Accounts"`
		} `json:"Data"`
	} `json:"Response"`
}

const packageEndLayout = "2006-01-02 15:04:05"

// Credits returns the account's spendable credits.
func (c *Client) Credits(a *auth.Account) (int64, error) {
	now := time.Now()
	body := map[string]any{
		"PageNumber":               1,
		"PageSize":                 100,
		"ProductCode":              "p_tcaca",
		"Status":                   []int{0, 3},
		"PackageEndTimeRangeBegin": now.Format(packageEndLayout),
		"PackageEndTimeRangeEnd":   now.Add(365 * 101 * 24 * time.Hour).Format(packageEndLayout),
	}
	data, err := c.billingMeterJSON(a, c.billingMeterPaths(a), http.MethodPost, body)
	if err != nil {
		return 0, err
	}
	var resp userResourceResp
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, fmt.Errorf("resource parse: %w", err)
	}
	var remain int64
	for _, acct := range resp.Response.Data.Accounts {
		r := packageRemain(acct.CycleCapacitySize, acct.CycleCapacityRemain, acct.CycleCapacityUsed,
			acct.CapacitySize, acct.CapacityRemain, acct.CapacityUsed)
		remain += r
	}
	return remain, nil
}

// packageRemain picks the cycle bucket when it exists, otherwise the overall
// one, clamping to [0,size] so dirty upstream data cannot inflate a balance.
func packageRemain(cycleSize, cycleRemain, cycleUsed, size, remain, used int64) int64 {
	if cycleSize > 0 {
		r := cycleRemain
		if r < 0 {
			r = 0
		}
		if r > cycleSize {
			r = cycleSize
		}
		if d := cycleSize - r; cycleUsed > d {
			if cycleSize >= cycleUsed {
				r = cycleSize - cycleUsed
			}
		}
		return r
	}
	if remain < 0 {
		return 0
	}
	if remain > size && size > 0 {
		remain = size
	}
	return remain
}

// DailyCheckin performs the daily check-in. A duplicate check-in is reported as
// an error; callers use IsAlreadyCheckin to treat it as success.
func (c *Client) DailyCheckin(a *auth.Account) error {
	_, err := c.billingMeterJSON(a, c.checkinMeterPaths(a), http.MethodPost, map[string]any{})
	return err
}

// IsAlreadyCheckin reports whether err means "already checked in today". Only
// classified upstream errors qualify: a network hiccup must not be recorded as
// a successful check-in.
func IsAlreadyCheckin(err error) bool {
	var ue *Error
	if !errors.As(err, &ue) {
		return false
	}
	return alreadyCheckinRule.hit(ue.Msg, strings.ToLower(ue.Msg))
}

// IsCheckinInactive reports whether err means the upstream daily check-in
// campaign is not open or has expired (e.g. code=10001 "签到活动未开启或已过期").
func IsCheckinInactive(err error) bool {
	var ue *Error
	if !errors.As(err, &ue) {
		return false
	}
	return checkinInactiveRule.hit(ue.Msg, strings.ToLower(ue.Msg))
}

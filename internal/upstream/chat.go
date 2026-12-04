package upstream

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"git.nite07.com/nite/workbuddy-gateway/internal/auth"
	"git.nite07.com/nite/workbuddy-gateway/internal/logfmt"
)

const (
	chatCompletionsPath = "/v2/chat/completions"
	chatConsolePath     = "/console/chat/completions"

	// gzipBodyThreshold: below this a chat body is sent uncompressed. Long
	// contexts run to megabytes, where compression is a real latency win.
	gzipBodyThreshold = 64 << 10
	// channelBlockTTL: how long an account that tripped the channel check is
	// routed to /console first.
	channelBlockTTL = 10 * time.Minute
)

// Client talks to the CodeBuddy upstream.
type Client struct {
	// HTTP is used for short calls; ChatHTTP carries SSE streams and has no
	// total timeout (first byte is bounded by ResponseHeaderTimeout).
	HTTP     *http.Client
	ChatHTTP *http.Client

	HeaderTimeout time.Duration
	IdleTimeout   time.Duration

	// Identity the upstream expects to see. The defaults reproduce the official
	// desktop client; see headers.go for why each value is what it is.
	UserAgent     string
	ClientVersion string
	CliVersion    string
	UAStyle       string
	ClientName    string

	DeviceToken     string
	DeviceTokenFile string
	PassthroughIP   bool

	SanitizeFingerprints bool
	GzipBody             bool

	// Operator-controlled system prompt rewrite; empty mode means untouched.
	PromptMode string
	PromptText string

	GlobalEnabled     bool
	ChatBaseCN        string
	ChatBaseGlobal    string
	BillingBaseCN     string
	BillingBaseGlobal string

	channelBlockedMu sync.Mutex
	channelBlocked   map[string]time.Time

	// efforts caches what each model accepts, per realm. The rewrite pipeline
	// downgrades illegal levels instead of letting the upstream reject the
	// request, so the catalogue has to reach the request path.
	effortsMu      sync.RWMutex
	efforts        map[string]map[string][]string
	defaultEfforts map[string]map[string]string
}

// New returns a client configured for the official desktop fingerprint.
func New() *Client {
	tr := newTransport()
	return &Client{
		HTTP:                 &http.Client{Timeout: 120 * time.Second, Transport: tr},
		ChatHTTP:             &http.Client{Timeout: 0, Transport: tr},
		SanitizeFingerprints: true,
		GzipBody:             true,
		ChatBaseCN:           "https://copilot.tencent.com",
		BillingBaseCN:        "https://www.codebuddy.cn",
		GlobalEnabled:        true,
	}
}

func (c *Client) chatHTTP() *http.Client {
	if c.ChatHTTP != nil {
		return c.ChatHTTP
	}
	return c.HTTP
}

// chatHTTPFor keeps the per-account egress hook out of the hot path: accounts
// share one transport until per-account routes are wired up.
func (c *Client) chatHTTPFor(*auth.Account) (*http.Client, error) { return c.chatHTTP(), nil }

func (c *Client) globalOn(a *auth.Account) bool {
	return c.GlobalEnabled && a != nil && a.Realm() == auth.RealmGlobal
}

func (c *Client) chatBase(a *auth.Account) string {
	if c.globalOn(a) {
		if c.ChatBaseGlobal != "" {
			return c.ChatBaseGlobal
		}
		return "https://www.workbuddy.ai"
	}
	return c.ChatBaseCN
}

// prepareBody applies the request rewrite pipeline and the cache-key injection.
func (c *Client) prepareBody(body []byte, uid, conversationID, realm string) []byte {
	efforts, defaults := c.effortsSnapshot(realm)
	body = PrepareBodyOptWithEffortsAndDefault(body, c.SanitizeFingerprints, efforts, defaults)
	// Operator prompt runs after sanitising: the client's text is already the
	// upstream-compatible wording, so appending keeps both sets of rules.
	body = ApplyPrompt(body, c.PromptMode, c.PromptText)
	return InjectPromptCacheKey(body, uid, conversationID)
}

// ChatStream sends a chat request and returns the upstream body stream.
//
// Errors carry the classified kind so the pool can decide the cooldown without
// re-parsing the body.
func (c *Client) ChatStream(ctx context.Context, a *auth.Account, body []byte, clientIP string, meta ChatMeta) (io.ReadCloser, int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	prepared := c.prepareBody(body, a.UID, meta.ConversationID, a.Realm())
	if c.globalOn(a) {
		prepared = ensureConsoleSystem(prepared)
	}
	chatClient, err := c.chatHTTPFor(a)
	if err != nil {
		return nil, 0, nil, err
	}
	paths := c.chatPaths(a)
	outBody, contentEncoding := c.outboundBody(prepared)
	gzipRetried := false
	channelRetried := false
	var primaryChannelRaw []byte
	var primaryChannelErr *Error

	for i := 0; i < len(paths); i++ {
		path := paths[i]
		req, err := http.NewRequest(http.MethodPost, c.chatBase(a)+path, bytes.NewReader(outBody))
		if err != nil {
			return nil, 0, nil, err
		}
		c.ChatHeaders(req, a, clientIP, meta)
		if contentEncoding != "" {
			req.Header.Set("Content-Encoding", contentEncoding)
		}
		reqCtx, cancel := context.WithCancel(ctx)
		req = req.WithContext(reqCtx)
		resp, err := chatClient.Do(req)
		if err != nil {
			cancel()
			log.Printf("ERR: [upstream] chat acct=%s: transport: %v", logfmt.Label(a.UID, a.Nickname), err)
			roundTripCloseIdle(chatClient.Transport)
			return nil, 0, nil, err
		}
		if resp.StatusCode < 400 {
			// Cancel ownership moves to monitorBody; its Close cancels the stream.
			return monitorBody(resp.Body, c.IdleTimeout, cancel), resp.StatusCode, nil, nil
		}

		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		if rerr != nil {
			log.Printf("ERR: [upstream] chat acct=%s: read body: %v", logfmt.Label(a.UID, a.Nickname), rerr)
			return nil, 0, nil, fmt.Errorf("read body: %w", rerr)
		}
		// The upstream sometimes refuses compressed bodies; resend uncompressed
		// once, on the same path.
		if contentEncoding != "" && !gzipRetried && gzipUnsupported(resp.StatusCode, string(raw)) {
			gzipRetried = true
			contentEncoding = ""
			outBody = prepared
			log.Printf("INFO: [upstream] chat acct=%s: gzip rejected (%d), retrying uncompressed",
				logfmt.Label(a.UID, a.Nickname), resp.StatusCode)
			i--
			continue
		}
		kind := Classify(resp.StatusCode, string(raw))
		log.Printf("WARN: [upstream] chat acct=%s: %d %s body=%s",
			logfmt.Label(a.UID, a.Nickname), resp.StatusCode, kind, logfmt.Truncate(string(raw), 200))

		// A missing model on the fallback path is a property of the path, not of
		// the account: never cache it as a per-account model block.
		if kind == ErrModelBlocked && (i > 0 || path == chatConsolePath) {
			if path == chatConsolePath && i < len(paths)-1 {
				continue
			}
			kind = ErrFallbackModelMissing
			if primaryChannelErr != nil {
				return nil, primaryChannelErr.Status, primaryChannelRaw, primaryChannelErr
			}
		}
		// Channel check (11128): the /v2 path added a strict check that /console
		// still allows. Switch paths instead of blaming the account.
		if IsChannelCheck(string(raw)) {
			if path == chatCompletionsPath {
				primaryChannelRaw = raw
				primaryChannelErr = &Error{Kind: kind, Status: resp.StatusCode, Msg: string(raw)}
			}
			// A compressed body itself looks unlike the official client; drop it
			// before blaming the account.
			if contentEncoding != "" && !gzipRetried {
				gzipRetried = true
				contentEncoding = ""
				outBody = prepared
				log.Printf("WARN: [upstream] chat acct=%s: channel check on gzip body, retrying uncompressed",
					logfmt.Label(a.UID, a.Nickname))
				i--
				continue
			}
			c.markChannelBlocked(a.UID)
			if i < len(paths)-1 {
				log.Printf("WARN: [upstream] chat acct=%s: %s refused (%d), trying %s",
					logfmt.Label(a.UID, a.Nickname), path, resp.StatusCode, paths[i+1])
				continue
			}
			if !channelRetried {
				channelRetried = true
				i--
				continue
			}
		}
		if kind == ErrNone {
			return nil, resp.StatusCode, raw, nil
		}
		ue := &Error{Kind: kind, Status: resp.StatusCode, Msg: logfmt.Truncate(string(raw), 200)}
		if d, ok := ParseRetryAfter(resp.Header); ok {
			ue.RetryAfter = d
		}
		return nil, resp.StatusCode, raw, ue
	}
	return nil, 0, nil, fmt.Errorf("upstream: no chat path left")
}

func (c *Client) chatPaths(a *auth.Account) []string {
	// Only global accounts are pre-routed to /console: on CN, /console does not
	// serve several models, so an early switch would turn one 11128 into 11102
	// for every later request.
	if a != nil && a.Realm() != auth.RealmCN && c.channelBlockedFor(a.UID) {
		return []string{chatConsolePath, chatCompletionsPath}
	}
	return []string{chatCompletionsPath, chatConsolePath}
}

// outboundBody compresses large chat bodies. Compression failure falls back to
// the plain body rather than failing the request.
func (c *Client) outboundBody(body []byte) ([]byte, string) {
	if !c.GzipBody || len(body) < gzipBodyThreshold {
		return body, ""
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		return body, ""
	}
	if err := zw.Close(); err != nil {
		return body, ""
	}
	// Compressing already-compressed content makes the body larger and looks
	// less like the official client, which is what the channel check keys on.
	if buf.Len() >= len(body) {
		return body, ""
	}
	return buf.Bytes(), "gzip"
}

// gzipUnsupported reports whether a 4xx means "I cannot parse this body".
func gzipUnsupported(status int, raw string) bool {
	if status == http.StatusUnsupportedMediaType {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	// This list is the one the previous gateway measured against real
	// responses; do not widen it, a bare "parse" matches unrelated 400s and
	// doubles upstream traffic on every error storm.
	lower := []byte(toBeLower(raw))
	for _, needle := range [][]byte{
		[]byte("unmarshal chat params failed"), []byte("invalid character"),
		[]byte("cannot unmarshal"), []byte("unexpected end of json"),
		[]byte("invalid json"), []byte("failed to decode"),
		[]byte("content-encoding"), []byte("content encoding"), []byte("gzip"),
	} {
		if bytes.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func toBeLower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func (c *Client) markChannelBlocked(uid string) {
	if uid == "" {
		return
	}
	c.channelBlockedMu.Lock()
	defer c.channelBlockedMu.Unlock()
	if c.channelBlocked == nil {
		c.channelBlocked = make(map[string]time.Time)
	}
	c.channelBlocked[uid] = time.Now().Add(channelBlockTTL)
}

func (c *Client) channelBlockedFor(uid string) bool {
	if uid == "" {
		return false
	}
	c.channelBlockedMu.Lock()
	defer c.channelBlockedMu.Unlock()
	until, ok := c.channelBlocked[uid]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(c.channelBlocked, uid)
		return false
	}
	return true
}

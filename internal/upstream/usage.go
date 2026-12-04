// usage.go 从上游响应里读出逐请求用量。
//
// 上游在响应的 usage 对象里给出比 OpenAI 标准更多的字段（实测）：
//
//	{"prompt_tokens":47,"completion_tokens":169,"total_tokens":216,
//	 "credit":0.02,"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":47,
//	 "prompt_cache_write_tokens":0,"completion_thinking_tokens":147}
//
// 其中 credit 是本次请求的真实扣费（浮点），这是唯一能把消耗归到模型上的数据源：
// 余额接口只给快照，差值分不清是哪个模型花的。
//
// 两条口径（与参照实现一致）：
//   - 只采信上游 usage，不按字符数估算 token；
//   - credit 缺失 ≠ 0。字段没出现说明「没观测到扣费」，不是「免费」。
package upstream

// Usage is one request's usage as declared by the upstream.
type Usage struct {
	// Observed reports whether a usage object was present at all. Without it
	// every other field is meaningless.
	Observed bool

	PromptTokens     int64
	CompletionTokens int64
	CacheHitTokens   int64
	CacheMissTokens  int64
	CacheWriteTokens int64

	// Credit is the charge this request incurred. HasCredit separates a missing
	// field from an explicit zero.
	Credit    float64
	HasCredit bool
}

// Observe merges one upstream usage object into u. Later frames overwrite the
// fields they carry: the upstream's last usage frame is the authoritative one,
// while a field a frame omits keeps the earlier value instead of becoming zero.
func (u *Usage) Observe(m map[string]any) {
	if m == nil {
		return
	}
	u.Observed = true
	if v, ok := num64(m["prompt_tokens"]); ok {
		u.PromptTokens = int64(v)
	}
	if v, ok := num64(m["completion_tokens"]); ok {
		u.CompletionTokens = int64(v)
	}
	if v, ok := num64(m["prompt_cache_hit_tokens"]); ok {
		u.CacheHitTokens = int64(v)
	}
	if v, ok := num64(m["prompt_cache_miss_tokens"]); ok {
		u.CacheMissTokens = int64(v)
	}
	if v, ok := num64(m["prompt_cache_write_tokens"]); ok {
		u.CacheWriteTokens = int64(v)
	}
	if v, ok := num64(m["credit"]); ok {
		u.Credit = v
		u.HasCredit = true
	}
}

// UsageFromResponse extracts the usage of an aggregated (non-streaming)
// response. ok reports whether the response carried a usage object; a response
// without one is not an error, it is an unobserved request.
func UsageFromResponse(resp map[string]any) (Usage, bool) {
	m, ok := resp["usage"].(map[string]any)
	if !ok {
		return Usage{}, false
	}
	var u Usage
	u.Observe(m)
	return u, u.Observed
}

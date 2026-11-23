package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qanat/internal/antigravity"
	"qanat/internal/core/oauth"
	"qanat/internal/protocol"
	"qanat/internal/proxy"
)

// maxAntigravityCooldown bounds a 429's Retry-After: Google may name a quota
// reset hours away for one model while the account's other models still work.
const maxAntigravityCooldown = 10 * time.Minute

// unexplainedCooldown benches an account for a 429 that names no retry time.
// A real quota 429 carries Google's RetryInfo; a bare "Resource has been
// exhausted" is what a request Antigravity dislikes gets, and the default
// minute would lock every user out of the account for one bad request.
const unexplainedCooldown = 5 * time.Second

// sendAntigravity is send for Antigravity accounts (§7): the Messages body
// becomes a Cloud Code streamGenerateContent call, and the answer comes back
// as an Anthropic response, so forward and stream treat it like Claude's:
// 401 refreshes the sign-in, 429 cools the account down, usage is read from
// the translated events.
func (g *Gateway) sendAntigravity(r *http.Request, a *Account, sp *proxy.Spec, body []byte) (*http.Response, error) {
	model, _, _, err := protocol.ModelName(body)
	if err != nil {
		return anthropicResponse(http.StatusBadRequest, errorJSON("invalid_request_error", "Invalid request body: "+err.Error())), nil
	}
	if strings.HasSuffix(r.URL.Path, "count_tokens") {
		// Cloud Code has no token counter for the IDE's models; Claude Code
		// only sizes its context with this, so ~4 bytes a token will do.
		return anthropicResponse(http.StatusOK, fmt.Appendf(nil, `{"input_tokens":%d}`, len(body)/4)), nil
	}
	if body, err = g.inlineURLMedia(r.Context(), sp, body); err != nil {
		return anthropicResponse(http.StatusBadRequest, errorJSON("invalid_request_error", err.Error())), nil
	}
	session := r.Header.Get("X-Claude-Code-Session-Id")
	tr, err := antigravity.Translate(body, antigravity.Options{Model: model, Project: a.Project, Session: a.ID + ":" + session})
	if err != nil {
		return anthropicResponse(http.StatusBadRequest, errorJSON("invalid_request_error", "Invalid request body: "+err.Error())), nil
	}
	url := strings.TrimSuffix(a.baseURL(), "/") + "/v1internal:streamGenerateContent?alt=sse"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(tr.Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("User-Agent", oauth.AntigravityUserAgent)
	resp, err := g.proxies.Client(sp).Do(withConnectTrace(req, sp))
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		out := anthropicResponse(resp.StatusCode, antigravity.ErrorBody(resp.StatusCode, raw))
		if resp.StatusCode == http.StatusTooManyRequests {
			d := min(antigravity.RetryAfter(raw, time.Now()), maxAntigravityCooldown)
			if d <= 0 {
				d = unexplainedCooldown // ponytail: a 5s probe loop if a detail-free 429 is real quota; tune if it shows
			}
			out.Header.Set("Retry-After", strconv.Itoa(int(d.Round(time.Second)/time.Second)))
		}
		return out, nil
	}
	st := antigravity.NewStream(resp.Body, model, tr.Tools)
	if tr.Stream {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: st}, nil
	}
	msg, err := protocol.Collect(st)
	st.Close()
	if err != nil {
		return nil, fmt.Errorf("antigravity: %w", err) // nothing sent yet: the next account may answer
	}
	return anthropicResponse(http.StatusOK, msg), nil
}

func anthropicResponse(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func errorJSON(typ, msg string) []byte {
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
	return b
}

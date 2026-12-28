package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"
)

// Never forward private events to a proxy picked up from the environment
// or to a different endpoint supplied by the receiver.
var client = &http.Client{
	Transport:     &http.Transport{IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       10 * time.Second,
}

// Status is zero for a transport failure.
type Status int

func (s Status) Accepted() bool { return s >= 200 && s < 300 }

func (s Status) Retryable() bool {
	return s == 0 || s == http.StatusRequestTimeout || s == http.StatusTooEarly || s == http.StatusTooManyRequests || s >= 500 && s < 600
}

// Post returns only the HTTP status or zero for a transport failure. Neither
// the remote response body nor the request URL can reach errors or logs.
func (t Target) Post(ctx context.Context, event, id string, body []byte) Status {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return 0
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", id)
	req.Header.Set("X-Loom-Event", event)
	req.Header.Set("X-Loom-Delivery", id)
	req.Header.Set("X-Loom-Timestamp", timestamp)
	if len(t.secret) != 0 {
		mac := hmac.New(sha256.New, t.secret)
		mac.Write([]byte(timestamp + "."))
		mac.Write(body)
		req.Header.Set("X-Loom-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	res, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	return Status(res.StatusCode)
}

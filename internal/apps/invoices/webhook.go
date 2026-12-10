package invoices

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/models"
)

// Webhook headers the core sends (internal/webhooks/worker.go there).
const (
	headerSignature = "Invoices-Signature"
	headerEventID   = "Invoices-Event-Id"
)

// webhookTolerance is how far a signature's timestamp may be from now, in
// either direction. It bounds how long a captured delivery can be replayed;
// the event-id dedupe covers replays inside the window.
const webhookTolerance = 5 * time.Minute

// maxWebhookBody bounds a delivery. Payloads are a few hundred bytes.
const maxWebhookBody = 1 << 20

// webhookWorkTimeout bounds handling one verified event, detached from the
// core's connection.
const webhookWorkTimeout = 2 * time.Minute

var (
	errSigMissing  = errors.New("missing or malformed signature")
	errSigMismatch = errors.New("signature does not match")
	errSigExpired  = errors.New("signature timestamp outside tolerance")
)

// verifySignature checks the core's "t=<unix>,v1=<hex>" header: HMAC-SHA256
// over "<t>.<body>" with the endpoint's signing secret. Any of several v1
// values may match (the core sends more than one while rotating secrets);
// unknown keys are ignored. Same rules as the core's secret.VerifyWebhook.
func verifySignature(header string, body []byte, secret string, now time.Time) error {
	if secret == "" {
		return errSigMismatch
	}
	var ts string
	var sigs []string
	for part := range strings.SplitSeq(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if ts == "" || len(sigs) == 0 || err != nil {
		return errSigMissing
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts))
	m.Write([]byte{'.'})
	m.Write(body)
	want := m.Sum(nil)
	matched := false
	for _, s := range sigs {
		got, err := hex.DecodeString(s)
		if err == nil && hmac.Equal(got, want) {
			matched = true
		}
	}
	if !matched {
		return errSigMismatch
	}
	if now.Sub(time.Unix(unix, 0)).Abs() > webhookTolerance {
		return errSigExpired
	}
	return nil
}

// envelope is the body of every core webhook.
type envelope struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Created  string          `json:"created"`
	TenantID string          `json:"tenant_id"`
	Data     json.RawMessage `json:"data"`
}

// handleWebhook receives the core's events for the tenant named in the
// path. It answers 2xx for anything handled, ignored or already seen; 401
// for a bad signature; 500 when a handler failed, so the core retries.
func (a *App) handleWebhook(w http.ResponseWriter, r *http.Request) {
	// The core gives up on a delivery after 10 seconds and the approval
	// handler calls back into the core, so the work must not die with the
	// request: a half-done handler that then fails to forget the event id
	// would have its retry acknowledged as a duplicate and the event lost.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), webhookWorkTimeout)
	defer cancel()
	tenant, err := models.GetTenantBySlug(ctx, a.pool, r.PathValue("slug"))
	if err != nil || tenant == nil {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil || len(body) > maxWebhookBody {
		http.Error(w, "body too large or unreadable", http.StatusBadRequest)
		return
	}
	cfg, err := a.LoadConfig(ctx, tenant.ID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := verifySignature(r.Header.Get(headerSignature), body, cfg.WebhookSecret, a.now()); err != nil {
		slog.Warn("invoices: webhook rejected", "tenant_id", tenant.ID, "reason", err.Error())
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil || env.ID == "" || env.Type == "" {
		http.Error(w, "malformed event", http.StatusBadRequest)
		return
	}
	if hdr := r.Header.Get(headerEventID); hdr != "" && hdr != env.ID {
		http.Error(w, "event id mismatch", http.StatusBadRequest)
		return
	}
	fresh, err := recordEvent(ctx, a.pool, tenant.ID, env.ID, env.Type)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !fresh {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := a.handleEvent(ctx, tenant.ID, cfg, env); err != nil {
		slog.Error("invoices: webhook handler failed", "tenant_id", tenant.ID, "event_type", env.Type,
			"event_id", env.ID, "error", err)
		forgetEvent(ctx, a.pool, tenant.ID, env.ID)
		http.Error(w, "handler failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

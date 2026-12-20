package task

// What a triage run is shown: the batch of mail, fenced as data.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
	"time"

	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/models"
)

// triageExtraMax bounds a person's own notes for their triage.
const triageExtraMax = 2000

type briefMail struct {
	UID                          uint32
	Date, From, Subject, Snippet string
}

// triageBrief renders the batch. The mail sits between two lines carrying
// a marker made up for this run, after the mail was fetched: nothing a
// sender wrote can contain it, so nothing a sender wrote can close the
// fence early and pose as text from Kit.
func (a *TaskApp) triageBrief(ctx context.Context, k triageKey, in *models.EmailIntake, mails []email.Mail, dropped int, more bool) string {
	person := "this person"
	if u, err := models.GetUserByID(ctx, a.svc.pool, k.TenantID, k.UserID); err == nil && u != nil && u.DisplayName != nil && *u.DisplayName != "" {
		person = *u.DisplayName
	}
	oldest := time.Now()
	for _, m := range mails {
		if !m.Date.IsZero() && m.Date.Before(oldest) {
			oldest = m.Date
		}
	}
	// Sent mail is context only: it shows which threads are already
	// answered. Best effort, as in the legacy scan.
	sent, err := email.SearchSentSince(ctx, a.svc.pool, a.enc, k.TenantID, k.UserID, oldest.AddDate(0, 0, -1), triageBatchSize)
	if err != nil {
		slog.Warn("inbox triage: reading sent mail", "tenant_id", k.TenantID, "user_id", k.UserID, "error", err)
	}
	var sentRows []briefMail
	for _, m := range sent {
		sentRows = append(sentRows, briefMail{
			UID: m.UID, Date: briefDate(m.Date), From: briefLine(m.From), Subject: briefLine(m.Subject),
		})
	}
	rows := make([]briefMail, 0, len(mails))
	for _, m := range mails {
		rows = append(rows, briefMail{UID: m.UID, Date: briefDate(m.Date), From: m.From, Subject: m.Subject, Snippet: m.Snippet})
	}
	return mustRender("user_triage_brief.tmpl", map[string]any{
		"Person": person, "Count": len(rows), "Mails": rows, "Sent": sentRows, "Dropped": dropped, "More": more,
		"Mark":  "=====" + triageMark() + "=====",
		"Extra": briefExtra(extraInstructions(in)),
	})
}

func triageMark() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "MAIL-" + hex.EncodeToString(b)
}

func briefDate(t time.Time) string {
	if t.IsZero() {
		return "undated"
	}
	return t.UTC().Format("2006-01-02 15:04")
}

// briefLine is a header value on one line with nothing invisible in it.
func briefLine(s string) string {
	s = strings.Join(strings.Fields(email.StripInvisible(s)), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

func briefExtra(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > triageExtraMax {
		s = string(r[:triageExtraMax])
	}
	return s
}

func extraInstructions(in *models.EmailIntake) string {
	if in == nil {
		return ""
	}
	return in.ExtraInstructions
}

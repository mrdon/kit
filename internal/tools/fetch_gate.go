package tools

// Which web addresses a run may open without asking.
//
// Opening an address tells whoever owns it that Kit did, and tells them the
// address. A model that read a hostile email can put what it knows anywhere
// in one (path, host name, query), and a link in an email may confirm an
// address, unsubscribe someone or spend a sign-in link. So what counts is
// who wrote the address: Kit opens one a person typed to it or approved,
// exactly as they gave it, and asks about any other. The text of jobs,
// skills and rules does not count, because a model can write those.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/tools/approval"
	"github.com/mrdon/kit/internal/web"
)

// maxFollowedLinks is how many links on pages it was given a run may follow
// without asking. Few, because which links are followed can itself say
// something.
const maxFollowedLinks = 5

// mailTools return text that came from an email. Once a session has used
// one, links on a page are not followed either: the page may hold the same
// link the email asks for.
var mailTools = []string{"search_emails", "read_email", "get_task", "list_tasks"}

// ErrFetchNotAllowed is MayFetch's refusal.
var ErrFetchNotAllowed = errors.New("Kit only opens a web address a person typed to it or approved, and this is not one; ask the user to paste the link") //nolint:staticcheck // shown to the user as a sentence

// fetchTrail is what a run has opened so far.
type fetchTrail struct {
	links    map[string]bool // addresses on the same site as a page it opened
	followed int
}

// FetchGate gates a call that opens an address nobody vouched for. urlOf
// reads it from the call's arguments; "" means the call opens none. The
// tool's handler must call MayFetch before opening it.
func FetchGate(urlOf func(args json.RawMessage) string) GateHooks {
	return GateHooks{
		OwnCard: true,
		GateWhen: func(ec *ExecContext, args json.RawMessage) bool {
			raw := urlOf(args)
			if raw == "" {
				return false
			}
			ok, _ := ec.fetchKnown(raw)
			return !ok
		},
		GatePrepare: func(ec *ExecContext, args json.RawMessage) (GatePlan, error) {
			raw := urlOf(args)
			if raw == "" {
				return GatePlan{}, nil
			}
			hash, ok := fetchHash(raw)
			if !ok {
				return GatePlan{}, errors.New("that is not a plain http or https web address (the host must be in lower case, with no user name)")
			}
			return GatePlan{
				Preview: GateCardPreview{Title: "Open this web address?", Body: fetchCardBody(raw), ApproveLabel: "Open it"},
				Bind: func(ctx context.Context, cardID uuid.UUID) error {
					return models.RequestFetchURL(ctx, ec.Pool, ec.Tenant.ID, ec.User.ID, cardID, hash)
				},
			}, nil
		},
	}
}

// URLArg reads an address from the "url" argument.
func URLArg(args json.RawMessage) string {
	var in struct {
		URL string `json:"url"`
	}
	_ = json.Unmarshal(args, &in)
	return in.URL
}

func fetchCardBody(raw string) string {
	return "Kit wants to open this address:\n\n```\n" + strings.ReplaceAll(raw, "`", "%60") + "\n```\n\n" +
		"You haven't typed it to Kit, so it may come from an email or a web page, or Kit may have written it. " +
		"Whoever owns the site sees the whole address. Approve only if you recognize the site and nothing private is in it.\n\n" +
		"After you approve, Kit can open this exact address again without asking."
}

// MayFetch is the handler's own check, so no path to a handler skips the
// rule: a card a model wrote with create_decision carries an approval too,
// but not one of an address Kit showed.
func (ec *ExecContext) MayFetch(raw string) error {
	known, byLink := ec.fetchKnown(raw)
	if known {
		if byLink {
			ec.trail.followed++
		}
		return nil
	}
	hash, ok := fetchHash(raw)
	cardID, _, approved := approval.FromCtx(ec.Ctx)
	if !ok || !approved || ec.Pool == nil {
		return ErrFetchNotAllowed
	}
	ok, err := models.ApproveFetchURL(ec.Ctx, ec.Pool, ec.Tenant.ID, cardID, hash)
	if err != nil {
		return err
	}
	if !ok {
		return ErrFetchNotAllowed
	}
	return nil
}

// fetchKnown reports whether the run may open raw without asking, and
// whether that is only because a page it opened links there. Any doubt, a
// failed lookup included, is a no.
func (ec *ExecContext) fetchKnown(raw string) (known, byLink bool) {
	hash, ok := fetchHash(raw)
	if !ok || ec.Pool == nil || ec.Tenant == nil || ec.User == nil {
		return false, false
	}
	allowed, err := models.FetchURLAllowed(ec.Ctx, ec.Pool, ec.Tenant.ID, ec.User.ID, hash)
	if err != nil {
		slog.Warn("checking whether a fetch is allowed", "tenant_id", ec.Tenant.ID, "error", err)
		return false, false
	}
	if allowed {
		return true, false
	}
	if !ec.trail.links[hash] || ec.trail.followed >= maxFollowedLinks || ec.Session == nil {
		return false, false
	}
	mail, err := models.SessionCalledTool(ec.Ctx, ec.Pool, ec.Tenant.ID, ec.Session.ID, mailTools)
	if err != nil {
		slog.Warn("checking whether a session read mail", "tenant_id", ec.Tenant.ID, "error", err)
	}
	ok = err == nil && !mail
	return ok, ok
}

// notePage remembers the links to the same site on a page the run opened.
func (ec *ExecContext) notePage(raw string, page *web.Page) {
	from, err := url.Parse(raw)
	if err != nil {
		return
	}
	for _, l := range page.Links {
		u, err := url.Parse(l)
		if err != nil || u.Host != from.Host {
			continue
		}
		if hash, ok := fetchHash(l); ok {
			if ec.trail.links == nil {
				ec.trail.links = map[string]bool{}
			}
			ec.trail.links[hash] = true
		}
	}
}

// AllowTyped lets the run's person have Kit open the addresses in text,
// which must be exactly what they typed and nothing else.
func (ec *ExecContext) AllowTyped(text string) {
	if ec.Pool == nil || ec.Tenant == nil || ec.User == nil || ec.User.IsAgent {
		return
	}
	for hash := range typedHashes(text) {
		if err := models.AllowFetchURL(ec.Ctx, ec.Pool, ec.Tenant.ID, ec.User.ID, hash); err != nil {
			slog.Warn("recording a typed address", "tenant_id", ec.Tenant.ID, "error", err)
		}
	}
}

var (
	typedURLRE  = regexp.MustCompile(`(?i)https?://[^\s<>"|]+`)
	typedHostRE = regexp.MustCompile(`(?i)(?:^|[\s(<"'])((?:[a-z0-9-]+\.)+[a-z]{2,}(?:[/?][^\s<>"|]*)?)`)
)

// maxTypedURLs bounds the work one pasted message can cause.
const maxTypedURLs = 50

// typedHashes finds the addresses in a message, with or without a scheme.
// Slack writes a link as <address|label> with & escaped. One that ends in
// punctuation counts with each length of it, as it may be the sentence's.
func typedHashes(text string) map[string]bool {
	found := typedURLRE.FindAllString(text, maxTypedURLs)
	for _, m := range typedHostRE.FindAllStringSubmatch(text, maxTypedURLs) {
		found = append(found, "https://"+m[1])
	}
	out := map[string]bool{}
	for _, f := range found {
		f = strings.ReplaceAll(f, "&amp;", "&")
		for {
			if u, err := url.Parse(f); err == nil {
				u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
				if hash, ok := fetchHash(u.String()); ok {
					out[hash] = true
				}
			}
			if f == "" || !strings.ContainsRune(".,;:!?)]}'*_", rune(f[len(f)-1])) {
				break
			}
			f = f[:len(f)-1]
		}
	}
	return out
}

// fetchHash identifies an address by everything in it that reaches the
// other side: host, path and query, byte for byte. http and https count as
// the same, and a fragment is never sent. ok is false for an address with
// room to hide something the comparison would miss: a user name, or a host
// in mixed case (DNS sends it as written).
func fetchHash(raw string) (hash string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Host != strings.ToLower(u.Host) {
		return "", false
	}
	sum := sha256.Sum256([]byte(u.Host + u.RequestURI()))
	return hex.EncodeToString(sum[:]), true
}

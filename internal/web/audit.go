package web

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/radiopath/radiopath/internal/store"
)

// auditKey holds the *auditRecord of a request in its context.
const auditKey ctxKey = 3

// auditReads are reads logged at info level: somebody opened a shared page.
var auditReads = []string{"get-shared-link", "get-shared-coverage"}

// auditQuiet are POST operations that store nothing; they count as reads.
var auditQuiet = []string{"predict-hf", "predict-hf-map"}

// auditRecord collects what the audit line of one request says besides its operation and status. Request bodies are
// never read here, so a secret can only get into the log if a handler adds it.
type auditRecord struct {
	remote string
	actor  slog.Attr
	token  int64
	id     int64
	attrs  []slog.Attr
}

// startAudit puts an empty audit record for a request from remote into ctx.
func startAudit(ctx context.Context, remote string) context.Context {
	return context.WithValue(ctx, auditKey, &auditRecord{remote: remote, actor: slog.Group("actor", "type", "anonymous")})
}

// auditOf returns the audit record of a request, a throwaway one outside of requests.
func auditOf(ctx context.Context) *auditRecord {
	if rec, ok := ctx.Value(auditKey).(*auditRecord); ok {
		return rec
	}
	return &auditRecord{}
}

// auditActor names the user who makes the request, once it is proven who that is.
func auditActor(ctx context.Context, u store.User) {
	auditOf(ctx).actor = slog.Group("actor", "type", "user", "id", u.ID, "name", u.Name)
}

// auditOperator names the holder of the admin token as the actor.
func auditOperator(ctx context.Context) {
	auditOf(ctx).actor = slog.Group("actor", "type", "operator")
}

// auditID names the object of the request when its path does not: a new or a shared one.
func auditID(ctx context.Context, id int64) {
	auditOf(ctx).id = id
}

// auditAdd adds a value to the audit line; never a secret, an email address or a position.
func auditAdd(ctx context.Context, key string, value any) {
	rec := auditOf(ctx)
	rec.attrs = append(rec.attrs, slog.Any(key, value))
}

// auditChange adds the old and new state of the object; nil before means created, nil after deleted. Call it only
// after the change is saved, and only with values that may be in the log (see TestAuditViews).
func auditChange(ctx context.Context, before, after any) {
	if before != nil {
		auditAdd(ctx, "before", before)
	}
	if after != nil {
		auditAdd(ctx, "after", after)
	}
}

// audit is the huma middleware that writes one audit line per API operation.
func (s *Server) audit(ctx huma.Context, next func(huma.Context)) {
	next(ctx)
	o := ctx.Operation()
	s.writeAudit(ctx.Context(), auditLevel(o.OperationID, o.Method), o.OperationID, ctx.Status(), ctx.Param("id"))
}

// audited writes the audit line of a route outside the JSON API, named op.
func (s *Server) audited(op string, level slog.Level, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(startAudit(r.Context(), s.clientIP(r)))
		rec := &recorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.writeAudit(r.Context(), level, op, rec.code, r.PathValue("id"))
	})
}

// auditLevel returns the level of an API operation: info for changes and shared pages, debug for other reads.
func auditLevel(op, method string) slog.Level {
	if slices.Contains(auditQuiet, op) || (method == http.MethodGet && !slices.Contains(auditReads, op)) {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

// writeAudit logs the audit line of a request; a forbidden one is always worth info. pathID is the {id} of the path
// or empty.
func (s *Server) writeAudit(ctx context.Context, level slog.Level, op string, status int, pathID string) {
	if status == http.StatusForbidden {
		level = slog.LevelInfo
	}
	rec := auditOf(ctx)
	attrs := []slog.Attr{slog.String("op", op), slog.Int("status", status), rec.actor, slog.String("remote", rec.remote)}
	if rec.token != 0 {
		attrs = append(attrs, slog.Int64("api_token", rec.token))
	}
	id := rec.id
	if id == 0 {
		id, _ = strconv.ParseInt(pathID, 10, 64)
	}
	if id != 0 {
		attrs = append(attrs, slog.Int64("id", id))
	}
	s.Log.LogAttrs(ctx, level, "audit", append(attrs, rec.attrs...)...)
}

// auditRefused logs a request whose API token was refused before it reached an operation.
func (s *Server) auditRefused(ctx context.Context, e *authError) {
	auditAdd(ctx, "reason", e.msg)
	s.writeAudit(ctx, slog.LevelInfo, "api-token-refused", e.status, "")
}

// auditedSite is a site in the audit log, without its position: that is often somebody's home.
type auditedSite struct {
	Name           string  `json:"name"`
	AntennaHeightM float64 `json:"antenna_height_m"`
}

// auditSite returns the audit view of a site.
func auditSite(st store.Site) auditedSite {
	return auditedSite{Name: st.Name, AntennaHeightM: st.AntennaHeightM}
}

// auditedAntenna is an antenna in the audit log, without its pattern.
type auditedAntenna struct {
	Name    string         `json:"name"`
	GainDBi float64        `json:"gain_dbi"`
	FreqMHz *float64       `json:"freq_mhz,omitempty"`
	Source  string         `json:"source"`
	Manual  *ManualAntenna `json:"manual,omitempty"`
}

// auditAntenna returns the audit view of an antenna.
func auditAntenna(a Antenna) auditedAntenna {
	return auditedAntenna{Name: a.Name, GainDBi: a.GainDBi, FreqMHz: a.FreqMHz, Source: a.Source, Manual: a.Manual}
}

// auditedCoverage is a coverage in the audit log; Legend is missing while the default one is in use.
type auditedCoverage struct {
	CoverageInput
	Legend []LegendRow `json:"legend,omitempty"`
}

// auditCoverage returns the audit view of a coverage: its settings, with the site and antenna as IDs.
func auditCoverage(c Coverage) auditedCoverage {
	out := auditedCoverage{CoverageInput: c.CoverageInput}
	if c.CustomLegend {
		out.Legend = c.Legend
	}
	return out
}

// auditedToken is a new API token in the audit log.
type auditedToken struct {
	Name      string     `json:"name"`
	Scopes    []string   `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

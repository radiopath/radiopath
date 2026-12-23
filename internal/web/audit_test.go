package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/radiopath/radiopath/internal/store"
)

// auditLog collects the JSON log of a test server.
type auditLog struct {
	sync.Mutex
	buf, all bytes.Buffer
}

// Write implements io.Writer.
func (l *auditLog) Write(p []byte) (int, error) {
	l.Lock()
	defer l.Unlock()
	l.all.Write(p)
	return l.buf.Write(p)
}

// one returns the only audit line since the last call, which must be of op with status, and empties the log.
func (l *auditLog) one(t *testing.T, op string, status int) map[string]any {
	t.Helper()
	l.Lock()
	defer l.Unlock()
	text := l.buf.String()
	l.buf.Reset()
	var out []map[string]any
	for line := range strings.Lines(text) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if m["msg"] == "audit" {
			out = append(out, m)
		}
	}
	if len(out) != 1 || out[0]["op"] != op || out[0]["status"] != float64(status) || out[0]["remote"] == "" {
		t.Fatalf("want one audit line %s %d, got\n%s", op, status, text)
	}
	return out[0]
}

// at returns the value under the keys of a decoded JSON object as text.
func at(v any, keys ...string) string {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return fmt.Sprint(v)
}

func TestAuditLevel(t *testing.T) {
	for _, tc := range []struct {
		op, method string
		want       slog.Level
	}{
		{"update-site", "PUT", slog.LevelInfo},
		{"create-session", "POST", slog.LevelInfo},
		{"report-hf", "POST", slog.LevelInfo},
		{"get-shared-link", "GET", slog.LevelInfo},
		{"get-link", "GET", slog.LevelDebug},
		{"predict-hf", "POST", slog.LevelDebug},
	} {
		if got := auditLevel(tc.op, tc.method); got != tc.want {
			t.Errorf("auditLevel(%s) = %v, want %v", tc.op, got, tc.want)
		}
	}
	// the exceptions name operations that exist
	spec, err := (&Server{}).OpenAPI()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range slices.Concat(auditReads, auditQuiet) {
		if !strings.Contains(string(spec), `"operationId":"`+op+`"`) {
			t.Errorf("no operation %s", op)
		}
	}
}

// What nobody is logged in for is logged with its status, refused reads at debug level only, forbidden ones always.
func TestAuditStatus(t *testing.T) {
	log := &auditLog{}
	s := &Server{Log: slog.New(slog.NewJSONHandler(log, nil))}
	h := s.Handler()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/sites", nil))
	if log.buf.Len() != 0 {
		t.Errorf("refused read at info level: %s", log.buf.String())
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("DELETE", "/api/sites/7", nil))
	if m := log.one(t, "delete-site", 401); at(m, "actor", "type") != "anonymous" || at(m, "id") != "7" {
		t.Errorf("delete-site: %v", m)
	}
	s.audited("image", slog.LevelDebug, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	log.one(t, "image", 403)
}

// The types handlers pass to auditChange have no field for a secret, an address or a position.
func TestAuditViews(t *testing.T) {
	private := []string{"lat", "lon", "email", "password", "token", "url", "secret", "prefix", "site", "site_a", "site_b", "share", "bounds"}
	var walk func(v reflect.Type)
	walk = func(v reflect.Type) {
		for v.Kind() == reflect.Pointer || v.Kind() == reflect.Slice {
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct || v.PkgPath() == "time" {
			return
		}
		for f := range v.Fields() {
			if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); slices.Contains(private, name) {
				t.Errorf("%s carries %q", v, name)
			}
			walk(f.Type)
		}
	}
	for _, v := range []any{auditedSite{}, auditedAntenna{}, auditedCoverage{}, auditedToken{}, LinkInput{}, CoverageView{}} {
		walk(reflect.TypeOf(v))
	}
}

// Who did what, with old and new values, over the API, a token, a shared page and the admin panel; and nothing
// private in the log. DATABASE_URL=... go test ./internal/web/
func TestAudit(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("no DATABASE_URL")
	}
	ctx := context.Background()
	st, err := store.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	const name, password, address = "audituser", "audit-password-1", "audit@example.test"
	st.DeleteUser(ctx, name)
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	uid, err := st.CreateUser(ctx, name, hash)
	if err != nil {
		t.Fatal(err)
	}
	defer st.DeleteUser(ctx, name)
	if err := st.SetEmail(ctx, uid, address); err != nil {
		t.Fatal(err)
	}

	log := &auditLog{}
	const admin = "audit-admin-token-0123456789-0123456789"
	ts := httptest.NewUnstartedServer(nil)
	ts.Config.Handler = (&Server{Store: st, AdminToken: admin, TrustProxy: true, Log: slog.New(slog.NewJSONHandler(log, nil))}).Handler()
	ts.Start()
	defer ts.Close()
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ip := fmt.Sprintf("audit-%d", uid) // the rate limits count per address, so every run brings its own
	send := func(c *http.Client, method, path, token, contentType, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Forwarded-For", ip)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var out map[string]any
		json.Unmarshal(b, &out)
		return out
	}
	do := func(method, path, body string) map[string]any {
		t.Helper()
		return send(browser, method, path, "", "application/json", body)
	}

	do("POST", "/api/session", `{"name":"nobody@example.test","password":"wrong-secret"}`)
	if m := log.one(t, "create-session", 401); at(m, "login") != "(address)" || at(m, "actor", "type") != "anonymous" {
		t.Errorf("failed login: %v", m)
	}
	do("POST", "/api/session", fmt.Sprintf(`{"name":%q,"password":%q}`, address, password))
	if m := log.one(t, "create-session", 204); at(m, "actor", "name") != name || at(m, "remote") != ip {
		t.Errorf("login: %v", m)
	}

	site := func(n string, lat float64) string {
		return fmt.Sprintf(`{"name":%q,"lat":%g,"lon":9.87654,"antenna_height_m":10}`, n, lat)
	}
	a := at(do("POST", "/api/sites", site("Alpha", 47.12345)), "id")
	if m := log.one(t, "create-site", 201); at(m, "id") != a || at(m, "after", "name") != "Alpha" || m["before"] != nil {
		t.Errorf("create-site: %v", m)
	}
	b := at(do("POST", "/api/sites", site("Bravo", 47.54321)), "id")
	log.one(t, "create-site", 201)
	do("PUT", "/api/sites/"+a, site("Alpha 2", 47.22222))
	if m := log.one(t, "update-site", 200); at(m, "before", "name") != "Alpha" || at(m, "after", "name") != "Alpha 2" || m["position_changed"] != true {
		t.Errorf("update-site: %v", m)
	}
	do("PUT", "/api/sites/"+a, site("", 47.22222))
	if m := log.one(t, "update-site", 422); m["before"] != nil || m["after"] != nil {
		t.Errorf("refused update-site: %v", m)
	}

	link := func(freq int) string {
		return fmt.Sprintf(`{"name":"Hop","site_a_id":%s,"site_b_id":%s,"frequency_mhz":%d,"polarization":"vertical","tx_power_dbm":30,"rx_sensitivity_dbm":-100}`, a, b, freq)
	}
	l := at(do("POST", "/api/links", link(145)), "id")
	log.one(t, "create-link", 201)
	do("PUT", "/api/links/"+l, link(433))
	if m := log.one(t, "update-link", 200); at(m, "before", "frequency_mhz") != "145" || at(m, "after", "frequency_mhz") != "433" {
		t.Errorf("update-link: %v", m)
	}
	do("DELETE", "/api/sites/"+a, "")
	if m := log.one(t, "delete-site", 409); m["before"] != nil {
		t.Errorf("site in use: %v", m)
	}

	cov := at(do("POST", "/api/coverages", fmt.Sprintf(`{"name":"Area","site_id":%s,"frequency_mhz":145,"polarization":"vertical","tx_power_dbm":30,
		"rx_height_m":2,"rx_sensitivity_dbm":-100,"range_km":10,"resolution_m":100}`, a)), "id")
	log.one(t, "create-coverage", 201)
	do("PUT", "/api/coverages/"+cov+"/legend", `{"bins":[{"min_db":3,"color":"#ff0000"}]}`)
	if m := log.one(t, "set-coverage-legend", 204); at(m, "before", "legend") != "<nil>" || !strings.Contains(at(m, "after", "legend"), "#ff0000") {
		t.Errorf("legend: %v", m)
	}
	do("PUT", "/api/coverages/"+cov+"/view", `{"opacity":42,"overlays":[],"circles":true}`)
	if m := log.one(t, "set-coverage-view", 204); at(m, "after", "opacity") != "42" || at(m, "before", "opacity") != fmt.Sprint(store.DefaultOpacity) {
		t.Errorf("view: %v", m)
	}
	covShare := at(do("PUT", "/api/coverages/"+cov+"/share", ""), "url")
	covShare = covShare[strings.LastIndex(covShare, "/")+1:]
	if m := log.one(t, "share-coverage", 200); m["expires_at"] == nil {
		t.Errorf("share-coverage: %v", m)
	}
	send(http.DefaultClient, "GET", "/api/share/coverages/"+covShare, "", "", "")
	if m := log.one(t, "get-shared-coverage", 200); at(m, "id") != cov || at(m, "actor", "type") != "anonymous" {
		t.Errorf("shared coverage: %v", m)
	}

	secret := at(do("POST", "/api/me/tokens", fmt.Sprintf(`{"name":"Logger","scopes":["sites:read"],"password":%q}`, password)), "token")
	tok := log.one(t, "create-my-token", 201)
	if at(tok, "after", "scopes") != "[sites:read]" {
		t.Errorf("create-my-token: %v", tok)
	}
	send(http.DefaultClient, "DELETE", "/api/links/"+l, secret, "", "")
	if m := log.one(t, "delete-link", 403); at(m, "api_token") != at(tok, "id") || at(m, "actor", "name") != name {
		t.Errorf("forbidden for the token: %v", m)
	}
	unknown := tokenPrefix + strings.Repeat("x", 43)
	send(http.DefaultClient, "GET", "/api/sites", unknown, "", "")
	if m := log.one(t, "api-token-refused", 401); at(m, "reason") == "<nil>" {
		t.Errorf("unknown token: %v", m)
	}

	do("DELETE", "/api/links/"+l, "")
	if m := log.one(t, "delete-link", 204); at(m, "before", "name") != "Hop" || m["after"] != nil {
		t.Errorf("delete-link: %v", m)
	}
	do("GET", "/api/sites", "")
	if log.buf.Len() != 0 {
		t.Errorf("plain read at info level: %s", log.buf.String())
	}

	form := func(path string, v url.Values) {
		t.Helper()
		send(browser, "POST", path, "", "application/x-www-form-urlencoded", v.Encode())
	}
	form("/admin/users/"+name+"/delete", nil)
	log.one(t, "admin-delete-user", 401)
	form("/admin/login", url.Values{"token": {"wrong-secret"}})
	log.one(t, "admin-login", 401)
	form("/admin/login", url.Values{"token": {admin}})
	if m := log.one(t, "admin-login", 303); at(m, "actor", "type") != "operator" {
		t.Errorf("admin-login: %v", m)
	}
	form("/admin/users/"+name+"/delete", nil)
	if m := log.one(t, "admin-delete-user", 303); at(m, "target") != name || at(m, "id") != fmt.Sprint(uid) || at(m, "actor", "type") != "operator" {
		t.Errorf("admin-delete-user: %v", m)
	}

	for _, private := range []string{password, "wrong-secret", admin, address, "nobody@", secret, unknown, covShare, "47.12345", "47.54321", "47.22222", "9.87654"} {
		if strings.Contains(log.all.String(), private) {
			t.Errorf("%q is in the log", private)
		}
	}
}

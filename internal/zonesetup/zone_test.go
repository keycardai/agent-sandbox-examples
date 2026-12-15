package zonesetup_test

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/keycardai/keycard-go"

	"github.com/keycardai/agent-sandbox-examples/internal/zonesetup"
)

const (
	fakeClientID = "sa-1"
	fakeSecret   = "sa-secret"
	fakeToken    = "sa-token"
	fakeMaxPage  = 2

	issuerA       = "https://a.keycard.cloud"
	issuerB       = "https://b.keycard.cloud"
	exchangeCall  = "POST /service-account-token"
	listCall      = "GET /zones"
	getACall      = "GET /zones/zone-a"
	tokenPath     = "/service-account-token"
	listPath      = "/zones"
	getAPath      = "/zones/zone-a"
	providersA    = "/zones/zone-a/providers"
	credentialsA  = "/zones/zone-a/application-credentials" //nolint:gosec // G101: an API path, not a secret.
	emptyPageToA  = `{"items":[],"pagination":{"after_cursor":"A"}}`
	zoneA         = "zone-a"
	zoneB         = "zone-b"
	zoneD         = "zone-d"
	implicit      = "implicit"
	identifierKey = "identifier"
	required      = "required"
	typeKey       = "type"
	tokenType     = "token"
)

type fakeItem struct {
	id, issuer string
}

func (i fakeItem) key() string { return i.id }

func (i fakeItem) toJSON() map[string]any {
	return map[string]any{"id": i.id, "protocols": map[string]any{"oauth2": map[string]any{"issuer": i.issuer}}}
}

type fakeApp struct {
	id, identifier, consent string
}

func (a fakeApp) key() string { return a.id }

func (a fakeApp) toJSON() map[string]any {
	return map[string]any{"id": a.id, identifierKey: a.identifier, "consent": a.consent}
}

type fakeAPI struct {
	zones             []fakeItem
	providers         map[string][]fakeItem
	applications      map[string][]fakeApp
	filteredProviders []fakeProvider
	resources         []fakeResource
	secrets           []fakeVaultSecret
	users             []fakeUser
	credentials       []fakeCredential
	posts             [][]byte
	patches           [][]byte
	failPath          string
	failStatus        int
	handlers          map[string]http.HandlerFunc
	// tls makes serve start a TLS server and set roots to its certificate.
	tls   bool
	roots *x509.CertPool

	mu    sync.Mutex
	calls map[string]int
}

func (f *fakeAPI) serve(t *testing.T) string {
	t.Helper()
	f.calls = map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /service-account-token", f.token)
	mux.HandleFunc("GET /zones", f.authed(func(w http.ResponseWriter, r *http.Request) { writePage(w, r, f.zones) }))
	mux.HandleFunc("GET /zones/{id}", f.authed(f.get))
	mux.HandleFunc("GET /zones/{id}/providers", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.listProviders(w, r)
	}))
	f.serveResources(mux)
	f.serveUserAccess(mux)
	mux.HandleFunc("POST /zones/{id}/providers", f.authed(f.createProvider))
	mux.HandleFunc("GET /zones/{id}/applications", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		identifier := r.URL.Query().Get("filter[identifier]")
		var apps []fakeApp
		for _, app := range f.applications[r.PathValue("id")] {
			if identifier == "" || app.identifier == identifier {
				apps = append(apps, app)
			}
		}
		writePage(w, r, apps)
	}))
	mux.HandleFunc("POST /zones/{id}/applications", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.posts = append(f.posts, readBody(w, r))
		writeJSON(w, fakeApp{id: "application-new-" + strconv.Itoa(len(f.posts))}.toJSON())
	}))
	mux.HandleFunc("PATCH /zones/{id}/applications/{appID}", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.patches = append(f.patches, readBody(w, r))
		writeJSON(w, fakeApp{id: r.PathValue("appID"), consent: implicit}.toJSON())
	}))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls[r.Method+" "+r.URL.Path]++
		f.mu.Unlock()
		if r.URL.Path == f.failPath {
			w.WriteHeader(f.failStatus)
			return
		}
		if h, ok := f.handlers[r.URL.Path]; ok {
			h(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	if f.tls {
		server.StartTLS()
		f.roots = x509.NewCertPool()
		f.roots.AddCert(server.Certificate())
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	return server.URL
}

func (f *fakeAPI) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[call]
}

func (f *fakeAPI) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	if !ok || id != fakeClientID || secret != fakeSecret || r.PostFormValue("grant_type") != "client_credentials" {
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
		return
	}
	writeJSON(w, map[string]any{"access_token": fakeToken, "token_type": "Bearer", "expires_in": 3600})
}

func (f *fakeAPI) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fakeToken {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (f *fakeAPI) get(w http.ResponseWriter, r *http.Request) {
	i := slices.IndexFunc(f.zones, func(z fakeItem) bool { return z.id == r.PathValue("id") })
	if i < 0 {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, f.zones[i].toJSON())
}

func (f *fakeAPI) createProvider(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Protocols struct {
			Oauth2 struct {
				Issuer string `json:"issuer"`
			} `json:"oauth2"`
		} `json:"protocols"`
	}
	raw, err := io.ReadAll(r.Body)
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, raw)
	provider := fakeItem{"provider-new-" + strconv.Itoa(len(f.posts)), body.Protocols.Oauth2.Issuer}
	zone := r.PathValue("id")
	f.providers[zone] = append(f.providers[zone], provider)
	writeJSON(w, provider.toJSON())
}

type fakeProvider struct {
	id, identifier, typ string
}

func (p fakeProvider) key() string { return p.id }

func (p fakeProvider) toJSON() map[string]any {
	return map[string]any{"id": p.id, identifierKey: p.identifier, "type": p.typ}
}

type fakeResource struct {
	id, identifier string
	prefix         bool
	providerID     string
}

func (r fakeResource) key() string { return r.id }

func (r fakeResource) toJSON() map[string]any {
	return map[string]any{
		"id": r.id, identifierKey: r.identifier, "prefix": r.prefix, "credential_provider_id": r.providerID,
	}
}

type fakeVaultSecret struct {
	id, entityID string
}

func (s fakeVaultSecret) toJSON() map[string]any {
	return map[string]any{"id": s.id, "entity_id": s.entityID, "type": "token"}
}

func (f *fakeAPI) listProviders(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	identifier, typ := query.Get("filter[identifier]"), query.Get("filter[type]")
	if identifier == "" && typ == "" {
		writePage(w, r, f.providers[r.PathValue("id")])
		return
	}
	var found []fakeProvider
	for _, p := range f.filteredProviders {
		if (identifier == "" || p.identifier == identifier) && (typ == "" || p.typ == typ) {
			found = append(found, p)
		}
	}
	writePage(w, r, found)
}

func (f *fakeAPI) serveResources(mux *http.ServeMux) {
	mux.HandleFunc("GET /zones/{id}/resources", f.authed(func(w http.ResponseWriter, r *http.Request) {
		identifier := r.URL.Query().Get("filter[identifier]")
		var found []fakeResource
		for _, resource := range f.resources {
			if resource.identifier == identifier {
				found = append(found, resource)
			}
		}
		writePage(w, r, found)
	}))
	mux.HandleFunc("POST /zones/{id}/resources", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.posts = append(f.posts, readBody(w, r))
		writeJSON(w, fakeResource{id: "resource-new-" + strconv.Itoa(len(f.posts))}.toJSON())
	}))
	mux.HandleFunc("PATCH /zones/{id}/resources/{resourceID}", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.patches = append(f.patches, readBody(w, r))
		writeJSON(w, fakeResource{id: r.PathValue("resourceID")}.toJSON())
	}))
	mux.HandleFunc("GET /zones/{id}/secrets", f.authed(f.listSecrets))
	mux.HandleFunc("POST /zones/{id}/secrets", f.authed(f.createSecret))
	mux.HandleFunc("PATCH /zones/{id}/secrets/{secretID}", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.patches = append(f.patches, readBody(w, r))
		writeJSON(w, fakeVaultSecret{id: r.PathValue("secretID")}.toJSON())
	}))
}

func (f *fakeAPI) listSecrets(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	query := r.URL.Query()
	items := []any{}
	for _, secret := range f.secrets {
		if secret.entityID == query.Get("entity_id") {
			items = append(items, secret.toJSON())
		}
	}
	writeJSON(w, items)
}

func (f *fakeAPI) createSecret(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EntityID string `json:"entity_id"`
	}
	raw := readBody(w, r)
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, raw)
	secret := fakeVaultSecret{"secret-new-" + strconv.Itoa(len(f.posts)), body.EntityID}
	f.secrets = append(f.secrets, secret)
	writeJSON(w, secret.toJSON())
}

const (
	adaID         = "user-1"
	adaIdentifier = "ada-identifier"
)

type fakeUser struct {
	id, email, identifier string
}

func (u fakeUser) key() string { return u.id }

func (u fakeUser) toJSON() map[string]any {
	return map[string]any{"id": u.id, "email": u.email, "identifier": u.identifier}
}

type fakeCredential struct {
	id, applicationID, typ, providerID, subject string
	// version is left out of the JSON when it is 0, as the zone leaves out a
	// version 1 credential's version.
	version int
}

func (c fakeCredential) key() string { return c.id }

func (c fakeCredential) toJSON() map[string]any {
	credential := map[string]any{"id": c.id, "application_id": c.applicationID, typeKey: c.typ}
	if c.typ == tokenType {
		credential["provider_id"], credential["subject"] = c.providerID, c.subject
	}
	if c.version != 0 {
		credential["version"] = c.version
	}
	return credential
}

func (f *fakeAPI) serveUserAccess(mux *http.ServeMux) {
	mux.HandleFunc("GET /zones/{id}/users", f.authed(func(w http.ResponseWriter, r *http.Request) {
		var found []fakeUser
		for _, user := range f.users {
			if user.email == r.URL.Query().Get("filter[email]") {
				found = append(found, user)
			}
		}
		writePage(w, r, found)
	}))
	mux.HandleFunc("GET /zones/{id}/application-credentials", f.authed(func(w http.ResponseWriter, r *http.Request) {
		var found []fakeCredential
		for _, credential := range f.credentials {
			if credential.applicationID == r.URL.Query().Get("applicationId") {
				found = append(found, credential)
			}
		}
		writePage(w, r, found)
	}))
	mux.HandleFunc("POST /zones/{id}/application-credentials", f.authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.posts = append(f.posts, readBody(w, r))
		writeJSON(w, fakeCredential{
			id: "credential-new-" + strconv.Itoa(len(f.posts)), typ: tokenType, version: zonesetup.TokenCredentialVersion,
		}.toJSON())
	}))
}

func readBody(w http.ResponseWriter, r *http.Request) []byte {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
	}
	return raw
}

func writePage[T interface {
	key() string
	toJSON() map[string]any
}](w http.ResponseWriter, r *http.Request, all []T) {
	query := r.URL.Query()
	start := 0
	if after := query.Get("after"); after != "" {
		i := slices.IndexFunc(all, func(item T) bool { return item.key() == after })
		if i < 0 {
			http.Error(w, `{"error":"bad cursor"}`, http.StatusBadRequest)
			return
		}
		start = i + 1
	}
	size := fakeMaxPage
	if limit, err := strconv.Atoi(query.Get("limit")); err == nil && limit < size {
		size = limit
	}
	end := min(start+size, len(all))
	items := []any{}
	for _, item := range all[start:end] {
		items = append(items, item.toJSON())
	}
	cursor := ""
	if end < len(all) {
		cursor = all[end-1].key()
	}
	writeJSON(w, map[string]any{"items": items, "pagination": map[string]any{"after_cursor": cursor}})
}

const (
	cursorSecret   = "cursor-secret"
	redirectSecret = "redirect-secret"
)

func refuseLeaks(t *testing.T, err error) {
	t.Helper()
	for _, secret := range []string{fakeSecret, fakeToken, redirectSecret, cursorSecret, resourceToken} {
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("err = %v, which holds %q", err, secret)
		}
	}
}

func redirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/redirected?key="+redirectSecret, http.StatusTemporaryRedirect)
}

func badRedirect(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Location", "/redirected?key="+redirectSecret+"%zz")
	w.WriteHeader(http.StatusTemporaryRedirect)
}

func echoToken(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, `{"error":"`+fakeToken+`"}`, http.StatusInternalServerError)
}

func rawBody(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func pages(byCursor map[string]string) http.HandlerFunc {
	var served atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		if served.Add(1) > 10 {
			http.Error(w, `{"error":"too many pages"}`, http.StatusTooManyRequests)
			return
		}
		rawBody(byCursor[r.URL.Query().Get("after")])(w, r)
	}
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func TestConnect(t *testing.T) {
	t.Parallel()
	zones := []fakeItem{
		{zoneA, issuerA},
		{zoneB, issuerB},
		{"zone-c", "https://c.keycard.cloud"},
		{zoneD, "https://d.keycard.cloud"},
		{"zone-e", "https://e.keycard.cloud"},
	}
	cases := []struct {
		name       string
		zones      []fakeItem
		zoneURL    string
		zoneID     string
		secret     string
		failPath   string
		failStatus int
		handlers   map[string]http.HandlerFunc
		tls        bool
		wantZone   string
		wantErr    error
		wantCalls  map[string]int
	}{
		{
			name:  "a trailing slash on the issuer still matches",
			zones: []fakeItem{{"zone-s", "https://s.keycard.cloud/"}}, zoneURL: "https://s.keycard.cloud", wantZone: "zone-s",
		},
		{name: "a trailing slash on zone_url still matches", zoneURL: "https://c.keycard.cloud/", wantZone: "zone-c"},
		{name: "by id", zoneID: zoneD, wantZone: zoneD},
		{name: "an API with a private CA", zoneID: zoneD, tls: true, wantZone: zoneD},
		{name: "by id and url that match", zoneID: zoneB, zoneURL: issuerB, wantZone: zoneB},
		{
			name: "by url", zoneURL: issuerA, wantZone: zoneA,
			wantCalls: map[string]int{exchangeCall: 1, listCall: 3},
		},
		{name: "by url on the last page", zoneURL: "https://e.keycard.cloud", wantZone: "zone-e"},
		{
			name: "id and url that disagree", zoneID: zoneB, zoneURL: issuerA,
			wantErr: zonesetup.ErrZoneMismatch,
		},
		{
			name:    "two zones issue from zone_url",
			zones:   []fakeItem{{"zone-1", "https://x.keycard.cloud"}, {"zone-2", "https://x.keycard.cloud/"}},
			zoneURL: "https://x.keycard.cloud", wantErr: zonesetup.ErrZoneAmbiguous,
		},
		{name: "unknown zone id", zoneID: "zone-z", wantErr: zonesetup.ErrZoneNotFound},
		{name: "unknown zone url", zoneURL: "https://nope.keycard.cloud", wantErr: zonesetup.ErrZoneNotFound},
		{
			name: "a failed list request is sent once", zoneURL: issuerA,
			failPath: listPath, failStatus: http.StatusServiceUnavailable, wantErr: zonesetup.ErrAPI,
			wantCalls: map[string]int{listCall: 1},
		},
		{
			name: "a failed token request is sent once", zoneID: zoneA,
			failPath: tokenPath, failStatus: http.StatusBadGateway, wantErr: zonesetup.ErrAuth,
			wantCalls: map[string]int{exchangeCall: 1},
		},
		{
			name: "a failed zone request is sent once", zoneID: zoneA,
			failPath: getAPath, failStatus: http.StatusBadGateway, wantErr: zonesetup.ErrAPI,
			wantCalls: map[string]int{getACall: 1},
		},
		{
			name: "wrong secret", zoneID: zoneA, secret: "wrong", wantErr: zonesetup.ErrRefused,
			wantCalls: map[string]int{exchangeCall: 1, getACall: 0},
		},
		{
			name: "a malformed redirect on the token request is refused", zoneID: zoneA,
			handlers: map[string]http.HandlerFunc{tokenPath: badRedirect}, wantErr: zonesetup.ErrAuth,
		},
		{
			name: "a malformed redirect on the zone request is refused", zoneID: zoneA,
			handlers: map[string]http.HandlerFunc{getAPath: badRedirect}, wantErr: zonesetup.ErrAPI,
		},
		{
			name: "a redirected token request is refused", zoneID: zoneA,
			handlers: map[string]http.HandlerFunc{tokenPath: redirect}, wantErr: zonesetup.ErrAuth,
			wantCalls: map[string]int{exchangeCall: 1, "POST /redirected": 0},
		},
		{
			name: "a redirected zone request is refused", zoneID: zoneA,
			handlers: map[string]http.HandlerFunc{getAPath: redirect}, wantErr: zonesetup.ErrAPI,
			wantCalls: map[string]int{getACall: 1, "GET /redirected": 0},
		},
		{
			name: "a list error body that repeats the token", zoneURL: issuerA,
			handlers: map[string]http.HandlerFunc{listPath: echoToken}, wantErr: zonesetup.ErrAPI,
		},
		{
			name: "a zone error body that repeats the token", zoneID: zoneA,
			handlers: map[string]http.HandlerFunc{getAPath: echoToken}, wantErr: zonesetup.ErrAPI,
		},
		{
			name: "a null zone", zoneID: zoneA, wantErr: zonesetup.ErrAPI,
			handlers: map[string]http.HandlerFunc{getAPath: rawBody("null")},
		},
		{
			name: "a null zone page", zoneURL: issuerA, wantErr: zonesetup.ErrAPI,
			handlers: map[string]http.HandlerFunc{listPath: rawBody("null")},
		},
		{
			name: "a lowercase bearer token_type is accepted", zoneID: zoneA, wantZone: zoneA,
			handlers: map[string]http.HandlerFunc{
				tokenPath: rawBody(`{"access_token":"sa-token","token_type":"bearer"}`),
			},
		},
		{
			name: "a token response with a second object past the size limit", zoneID: zoneA, wantErr: zonesetup.ErrAuth,
			handlers: map[string]http.HandlerFunc{tokenPath: rawBody(
				`{"access_token":"sa-token","token_type":"Bearer"}` + strings.Repeat(" ", 1<<20) + `{"x":1}`,
			)},
		},
		{
			name: "a token response with another token_type", zoneID: zoneA, wantErr: zonesetup.ErrAuth,
			handlers: map[string]http.HandlerFunc{
				tokenPath: rawBody(`{"access_token":"sa-token","token_type":"mac"}`),
			},
		},
		{
			name: "a token response with trailing bytes", zoneID: zoneA, wantErr: zonesetup.ErrAuth,
			handlers: map[string]http.HandlerFunc{
				tokenPath: rawBody(`{"access_token":"sa-token","token_type":"bearer"} x`),
			},
		},
		{
			name: "a token response without token_type", zoneID: zoneA, wantErr: zonesetup.ErrAuth,
			handlers: map[string]http.HandlerFunc{tokenPath: rawBody(`{"access_token":"sa-token"}`)},
		},
		{
			name: "a token_type that repeats the secret", zoneID: zoneA, wantErr: zonesetup.ErrAuth,
			handlers: map[string]http.HandlerFunc{
				tokenPath: rawBody(`{"access_token":"sa-token","token_type":"` + fakeSecret + `"}`),
			},
		},
		{
			name: "a cursor cycle is refused", zoneURL: issuerA, wantErr: zonesetup.ErrAPI,
			handlers: map[string]http.HandlerFunc{listPath: pages(map[string]string{
				"":           `{"items":[],"pagination":{"after_cursor":"` + cursorSecret + `"}}`,
				cursorSecret: emptyPageToA,
				"A":          `{"items":[],"pagination":{"after_cursor":"` + cursorSecret + `"}}`,
			})},
			wantCalls: map[string]int{listCall: 3},
		},
		{
			name: "a zone after an empty page", zoneURL: issuerA, wantZone: zoneA,
			handlers: map[string]http.HandlerFunc{listPath: pages(map[string]string{
				"": emptyPageToA,
				"A": `{"items":[{"id":"zone-a","protocols":{"oauth2":{"issuer":"` + issuerA +
					`"}}}],"pagination":{"after_cursor":""}}`,
			})},
		},
		{
			name: "zone_id returns an error body with status 200", zoneID: zoneA, wantErr: zonesetup.ErrAPI,
			handlers: map[string]http.HandlerFunc{getAPath: rawBody(`{"error":"server failed"}`)},
		},
		{
			name: "zone_id returns another zone", zoneID: zoneA, wantErr: zonesetup.ErrAPI,
			handlers: map[string]http.HandlerFunc{getAPath: rawBody(`{"id":"zone-b"}`)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeAPI{
				zones: zones, failPath: tc.failPath, failStatus: tc.failStatus, handlers: tc.handlers, tls: tc.tls,
			}
			if tc.zones != nil {
				fake.zones = tc.zones
			}
			values := &zonesetup.Values{
				ManagementAPIURL:         fake.serve(t),
				ZoneURL:                  tc.zoneURL,
				ZoneID:                   tc.zoneID,
				ManagementServiceAccount: zonesetup.ManagementServiceAccountValues{ClientID: fakeClientID},
			}
			secret := fakeSecret
			if tc.secret != "" {
				secret = tc.secret
			}
			session, err := zonesetup.Connect(t.Context(), values,
				&zonesetup.Secrets{ManagementClientSecret: secret}, fake.roots)
			refuseLeaks(t, err)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("err = %v, want %v", err, tc.wantErr)
				}
			case err != nil:
				t.Errorf("err = %v", err)
			case session.Zone.ID != tc.wantZone:
				t.Errorf("zone = %s, want %s", session.Zone.ID, tc.wantZone)
			}
			for call, want := range tc.wantCalls {
				if got := fake.count(call); got != want {
					t.Errorf("%s sent %d times, want %d", call, got, want)
				}
			}
		})
	}
}

func connectZoneA(t *testing.T, fake *fakeAPI) *zonesetup.Session {
	t.Helper()
	values := &zonesetup.Values{
		ManagementAPIURL:         fake.serve(t),
		ZoneID:                   zoneA,
		ManagementServiceAccount: zonesetup.ManagementServiceAccountValues{ClientID: fakeClientID},
	}
	session, err := zonesetup.Connect(t.Context(), values, &zonesetup.Secrets{ManagementClientSecret: fakeSecret}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return session
}

const postProviderCall = "POST /zones/zone-a/providers"

func createProvider(t *testing.T, session *zonesetup.Session, fake *fakeAPI, issuer string) string {
	t.Helper()
	providerID, err := session.CreateProvider(t.Context(), issuer)
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if got := fake.count(postProviderCall); got != 1 {
		t.Fatalf("CreateProvider sent %d POSTs, want 1", got)
	}
	want := map[string]any{
		identifierKey: issuer,
		"name":        "Kubernetes cluster oidc.example.com",
		"description": "OIDC issuer of the Kubernetes cluster that runs the sandboxes",
		"protocols":   map[string]any{"oauth2": map[string]any{"issuer": issuer}},
	}
	var got map[string]any
	if err := json.Unmarshal(fake.posts[0], &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("created provider %s, want %v", fake.posts[0], want)
	}
	return providerID
}

func TestProvider(t *testing.T) {
	t.Parallel()
	const (
		cluster   = "https://oidc.example.com/id/X"
		providerK = "provider-k"
		created1  = "provider-new-1"
	)
	other := []fakeItem{{"provider-1", "https://github.com"}, {"provider-2", "https://other.example.com"}}
	cases := []struct {
		name      string
		providers []fakeItem
		handlers  map[string]http.HandlerFunc
		create    bool
		wantID    string
		wantErr   error
	}{
		{
			name: "one match on a later page", providers: append(other[:2:2], fakeItem{providerK, cluster}),
			wantID: providerK,
		},
		{name: "FindProvider with none returns no id", providers: other},
		{name: "none is created", providers: other, create: true, wantID: created1},
		{
			name:      "two matches are refused",
			providers: []fakeItem{{providerK, cluster}, {"provider-l", cluster}}, wantErr: zonesetup.ErrProviderAmbiguous,
		},
		{
			name: "a provider page of {} is refused", wantErr: zonesetup.ErrAPI,
			handlers: map[string]http.HandlerFunc{providersA: rawBody("{}")},
		},
		{
			name: "a match without an id is refused", providers: []fakeItem{{"", cluster}},
			wantErr: zonesetup.ErrAPI,
		},
		{
			name: "a trailing slash is another issuer", providers: []fakeItem{{"provider-s", cluster + "/"}},
			create: true, wantID: created1,
		},
		{
			name: "the identifier with another issuer is refused", wantErr: zonesetup.ErrProviderMismatch,
			handlers: map[string]http.HandlerFunc{providersA: rawBody(`{"items":[{"id":"provider-k",` +
				`"identifier":"` + cluster + `","protocols":{"oauth2":{"issuer":"` + cluster + `/"}}}],` +
				`"pagination":{"after_cursor":""}}`)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeAPI{
				zones: []fakeItem{{zoneA, issuerA}}, providers: map[string][]fakeItem{zoneA: tc.providers},
				handlers: tc.handlers,
			}
			session := connectZoneA(t, fake)
			providerID, err := session.FindProvider(t.Context(), cluster)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got := fake.count(postProviderCall); got != 0 {
				t.Fatalf("FindProvider sent %d POSTs", got)
			}
			if tc.create {
				if providerID != "" {
					t.Fatalf("FindProvider = %q, want no id", providerID)
				}
				providerID = createProvider(t, session, fake, cluster)
			}
			if providerID != tc.wantID {
				t.Errorf("id = %q, want %q", providerID, tc.wantID)
			}
		})
	}
}

func TestCreateProviderConflictFindsTheConcurrentProvider(t *testing.T) {
	t.Parallel()
	const cluster = "https://oidc.example.com/id/X"
	fake := &fakeAPI{zones: []fakeItem{{zoneA, issuerA}}, providers: map[string][]fakeItem{}}
	fake.handlers = map[string]http.HandlerFunc{providersA: func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if r.Method == http.MethodPost {
			fake.providers[zoneA] = append(fake.providers[zoneA], fakeItem{"provider-concurrent", cluster})
			w.WriteHeader(http.StatusConflict)
			return
		}
		writePage(w, r, fake.providers[zoneA])
	}}
	values := &zonesetup.Values{
		ManagementAPIURL:         fake.serve(t),
		ZoneID:                   zoneA,
		ManagementServiceAccount: zonesetup.ManagementServiceAccountValues{ClientID: fakeClientID},
	}
	session, err := zonesetup.Connect(t.Context(), values, &zonesetup.Secrets{ManagementClientSecret: fakeSecret}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	providerID, err := session.CreateProvider(t.Context(), cluster)
	if err != nil || providerID != "provider-concurrent" {
		t.Fatalf("CreateProvider = %q, %v, want provider-concurrent", providerID, err)
	}
}

func TestApplication(t *testing.T) {
	t.Parallel()
	const (
		postCall  = "POST /zones/zone-a/applications"
		patchCall = "PATCH /zones/zone-a/applications/application-k"
		appK      = "application-k"
	)
	identifier := zonesetup.ApplicationIdentifier("agents")
	other := fakeApp{"application-1", zonesetup.ApplicationIdentifier("other"), implicit}
	cases := []struct {
		name         string
		apps         []fakeApp
		handlers     map[string]http.HandlerFunc
		wantID       string
		wantErr      error
		wantPatchErr error
		wantPost     string
		wantPatch    string
	}{
		{
			name:   "found with implicit consent is not written",
			apps:   []fakeApp{other, {appK, identifier, implicit}},
			wantID: appK,
		},
		{
			name: "none is created with implicit consent", apps: []fakeApp{other}, wantID: "application-new-1",
			wantPost: `{"identifier":"urn:keycard:sandbox-proxy:agents","name":"Sandbox Egress Proxy",` +
				`"description":"Egress proxy sidecar that mints credentials for sandboxes in namespace agents",` +
				`"consent":"implicit"}`,
		},
		{
			name: "found with required consent is set to implicit", apps: []fakeApp{{appK, identifier, required}},
			wantID: appK, wantPatch: `{"consent":"implicit"}`,
		},
		{
			name: "two matches are refused", wantErr: zonesetup.ErrApplicationAmbiguous,
			apps: []fakeApp{{appK, identifier, implicit}, {"application-l", identifier, implicit}},
		},
		{
			name: "a null update response is refused", apps: []fakeApp{{appK, identifier, required}},
			handlers: map[string]http.HandlerFunc{"/zones/zone-a/applications/application-k": rawBody("null")},
			wantID:   appK, wantPatchErr: zonesetup.ErrAPI,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeAPI{
				zones: []fakeItem{{zoneA, issuerA}}, applications: map[string][]fakeApp{zoneA: tc.apps},
				handlers: tc.handlers,
			}
			session := connectZoneA(t, fake)
			app, err := session.FindApplication(t.Context(), identifier)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if fake.count(postCall)+fake.count(patchCall) != 0 {
				t.Fatalf("FindApplication wrote to the zone")
			}
			applicationID := app.ID
			if tc.wantPost != "" {
				if applicationID != "" {
					t.Fatalf("FindApplication = %s, want none", applicationID)
				}
				if applicationID, err = session.CreateApplication(t.Context(), identifier, "agents"); err != nil {
					t.Fatalf("CreateApplication: %v", err)
				}
			}
			if app.Consent == required {
				err = session.SetApplicationConsentImplicit(t.Context(), applicationID)
				if !errors.Is(err, tc.wantPatchErr) {
					t.Fatalf("SetApplicationConsentImplicit: err = %v, want %v", err, tc.wantPatchErr)
				}
			}
			if applicationID != tc.wantID {
				t.Errorf("id = %q, want %q", applicationID, tc.wantID)
			}
			assertBodies(t, postCall, fake.posts, tc.wantPost)
			assertBodies(t, "PATCH", fake.patches, tc.wantPatch)
		})
	}
}

func assertBodies(t *testing.T, call string, got [][]byte, want string) {
	t.Helper()
	if want == "" {
		if len(got) != 0 {
			t.Errorf("sent %d %s, want none", len(got), call)
		}
		return
	}
	var gotBody, wantBody map[string]any
	if len(got) != 1 || json.Unmarshal(got[0], &gotBody) != nil || json.Unmarshal([]byte(want), &wantBody) != nil ||
		!reflect.DeepEqual(gotBody, wantBody) {
		t.Errorf("%s bodies = %q, want one %s", call, got, want)
	}
}

const (
	resourceToken  = "resource-token-secret"
	githubAPI      = "https://api.github.com"
	providerGH     = "provider-gh"
	providerVault  = "provider-vault"
	resourceK      = "resource-k"
	keycardVault   = "keycard-vault"
	githubProvider = "github"
)

func TestResource(t *testing.T) {
	t.Parallel()
	const postCall = "POST /zones/zone-a/resources"
	github := fakeProvider{providerGH, githubProvider, "external"}
	vault := fakeProvider{providerVault, keycardVault, keycardVault}
	named := zonesetup.ResourceValues{
		Identifier:         githubAPI,
		Name:               "GitHub API",
		Prefix:             true,
		CredentialProvider: githubProvider,
	}
	//nolint:gosec // G101: SecretEnv names a variable, not a credential.
	static := zonesetup.ResourceValues{
		Identifier: githubAPI,
		Name:       "GitHub API",
		SecretEnv:  "GITHUB_TOKEN",
	}
	apiKey := static
	apiKey.CredentialPlacement = &zonesetup.CredentialPlacement{
		Type: zonesetup.PlacementAPIKey, In: "scheme", Name: "Token", SchemeParameter: "key",
	}
	cases := []struct {
		name      string
		resource  zonesetup.ResourceValues
		providers []fakeProvider
		resources []fakeResource
		handlers  map[string]http.HandlerFunc
		wantID    string
		wantErr   error
		wantPost  string
		wantPatch string
	}{
		{
			name:      "found with its settings is not written",
			resource:  named,
			providers: []fakeProvider{github, vault},
			resources: []fakeResource{
				{"resource-1", githubAPI + "/x", true, providerGH},
				{resourceK, githubAPI, true, providerGH},
			},
			wantID: resourceK,
		},
		{
			name: "none is created", resource: named, providers: []fakeProvider{github}, wantID: "resource-new-1",
			wantPost: `{"identifier":"https://api.github.com","name":"GitHub API","prefix":true,` +
				`"credential_provider_id":"provider-gh"}`,
		},
		{
			name: "none is created with its placement", resource: apiKey, providers: []fakeProvider{vault},
			wantID: "resource-new-1",
			wantPost: `{"identifier":"https://api.github.com","name":"GitHub API","prefix":false,` +
				`"credential_provider_id":"provider-vault","credential_placement":` +
				`{"type":"keycard-api-key","in":"scheme","name":"Token","scheme_parameter":"key"}}`,
		},
		{
			name: "found with another prefix and provider is patched, removing any placement", resource: static,
			providers: []fakeProvider{github, vault}, resources: []fakeResource{{resourceK, githubAPI, true, providerGH}},
			wantID: resourceK,
			wantPatch: `{"prefix":false,"credential_provider_id":"provider-vault",` +
				`"credential_placement":null}`,
		},
		{
			name: "a null patch response is refused", resource: static,
			providers: []fakeProvider{vault}, resources: []fakeResource{{resourceK, githubAPI, true, providerGH}},
			handlers: map[string]http.HandlerFunc{"/zones/zone-a/resources/resource-k": rawBody("null")},
			wantID:   resourceK, wantErr: zonesetup.ErrAPI,
		},
		{
			name: "two resources are refused", resource: named, providers: []fakeProvider{github},
			resources: []fakeResource{{resourceK, githubAPI, true, providerGH}, {"resource-l", githubAPI, true, providerGH}},
			wantErr:   zonesetup.ErrResourceAmbiguous,
		},
		{
			name: "a missing named provider is refused", resource: named, providers: []fakeProvider{vault},
			wantErr: zonesetup.ErrProviderNotFound,
		},
		{
			name: "a zone without a vault provider is refused", resource: static, providers: []fakeProvider{github},
			wantErr: zonesetup.ErrProviderNotFound,
		},
		{
			name: "two vault providers are refused", resource: static,
			providers: []fakeProvider{vault, {"provider-vault-2", "other-vault", keycardVault}},
			wantErr:   zonesetup.ErrProviderAmbiguous,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeAPI{
				zones: []fakeItem{
					{zoneA, issuerA},
				},
				filteredProviders: tc.providers,
				resources:         tc.resources,
				handlers:          tc.handlers,
			}
			session := connectZoneA(t, fake)
			providerID, err := session.ResourceProvider(t.Context(), tc.resource)
			if err == nil {
				var found keycard.Resource
				found, err = session.FindResource(t.Context(), tc.resource.Identifier)
				resourceID := found.ID
				switch {
				case err != nil:
				case tc.wantPost != "":
					resourceID, err = session.CreateResource(t.Context(), tc.resource, providerID)
				case found.Prefix != tc.resource.Prefix || found.CredentialProviderID != providerID:
					err = session.PatchResource(t.Context(), resourceID, tc.resource, providerID)
				}
				if resourceID != tc.wantID {
					t.Errorf("id = %q, want %q", resourceID, tc.wantID)
				}
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			assertBodies(t, postCall, fake.posts, tc.wantPost)
			assertBodies(t, "PATCH", fake.patches, tc.wantPatch)
		})
	}
}

func TestSecret(t *testing.T) {
	t.Parallel()
	fake := &fakeAPI{zones: []fakeItem{{zoneA, issuerA}}, secrets: []fakeVaultSecret{{"secret-other", "resource-1"}}}
	session := connectZoneA(t, fake)
	secret, err := session.FindSecret(t.Context(), resourceK)
	if err != nil || secret.ID != "" {
		t.Fatalf("FindSecret = %q, %v, want none", secret.ID, err)
	}
	if err = session.CreateSecret(t.Context(), resourceK, githubToken, resourceToken); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	assertBodies(t, "POST", fake.posts,
		`{"name":"GITHUB_TOKEN","entity_id":"resource-k","data":{"type":"token","token":"resource-token-secret"}}`)
	secret, err = session.FindSecret(t.Context(), resourceK)
	if err != nil || secret.ID != "secret-new-1" || secret.Type != keycard.SecretTypeToken {
		t.Fatalf("FindSecret = %q %q, %v, want secret-new-1 token", secret.ID, secret.Type, err)
	}
	if err = session.UpdateSecret(t.Context(), secret.ID, githubToken, resourceToken); err != nil {
		t.Fatalf("UpdateSecret: %v", err)
	}
	assertBodies(t, "PATCH", fake.patches, `{"data":{"type":"token","token":"resource-token-secret"}}`)
	fake.posts, fake.patches = nil, nil
	password := githubToken
	password.Username = clientName
	if err = session.CreateSecret(t.Context(), resourceK, password, resourceToken); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	assertBodies(t, "POST", fake.posts, `{"name":"GITHUB_TOKEN","entity_id":"resource-k",`+
		`"data":{"type":"password","username":"client-1","password":"resource-token-secret"}}`)
}

// githubToken is a resource whose token GITHUB_TOKEN holds.
//
//nolint:gochecknoglobals,gosec // G101: SecretEnv names a variable, not a credential.
var githubToken = zonesetup.ResourceValues{Identifier: githubAPI, SecretEnv: "GITHUB_TOKEN"}

func TestSecretErrorsHoldNoToken(t *testing.T) {
	t.Parallel()
	echo := func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, string(readBody(w, r)), http.StatusInternalServerError)
	}
	fake := &fakeAPI{
		zones: []fakeItem{{zoneA, issuerA}},
		handlers: map[string]http.HandlerFunc{
			"/zones/zone-a/secrets":          echo,
			"/zones/zone-a/secrets/secret-k": echo,
		},
	}
	session := connectZoneA(t, fake)
	for name, err := range map[string]error{
		"CreateSecret": session.CreateSecret(t.Context(), resourceK, githubToken, resourceToken),
		"UpdateSecret": session.UpdateSecret(t.Context(), "secret-k", githubToken, resourceToken),
		"DeleteSecret": session.DeleteSecret(t.Context(), "secret-k"),
	} {
		refuseLeaks(t, err)
		if !errors.Is(err, zonesetup.ErrAPI) {
			t.Errorf("%s err = %v, want %v", name, err, zonesetup.ErrAPI)
		}
	}
}

func TestUserAccess(t *testing.T) {
	t.Parallel()
	const (
		appK      = "application-k"
		providerK = "provider-k"
		subject   = "system:serviceaccount:agents:user-1"
		email     = "ada@example.com"
		existingK = "credential-k"
	)
	ada := fakeUser{adaID, email, adaIdentifier}
	bob := fakeUser{"user-2", "bob@example.com", "bob-identifier"}
	cases := []struct {
		name        string
		users       []fakeUser
		credentials []fakeCredential
		handlers    map[string]http.HandlerFunc
		want        zonesetup.TokenCredential
		wantErr     error
		wantPost    string
	}{
		{
			name: "found is not written", users: []fakeUser{bob, ada},
			credentials: []fakeCredential{
				{"credential-1", appK, tokenType, providerK, "system:serviceaccount:agents:user-2", 0},
				{"credential-2", appK, "password", "", "", 0},
				{existingK, appK, tokenType, providerK, subject, 2},
			},
			want: zonesetup.TokenCredential{ID: existingK, Version: 2},
		},
		{
			name: "a credential without a version is version 1", users: []fakeUser{ada},
			credentials: []fakeCredential{{existingK, appK, tokenType, providerK, subject, 0}},
			want:        zonesetup.TokenCredential{ID: existingK, Version: 1},
		},
		{
			name: "an unknown version is refused", users: []fakeUser{ada},
			credentials: []fakeCredential{{existingK, appK, tokenType, providerK, subject, 3}},
			wantErr:     zonesetup.ErrAPI,
		},
		{
			name: "a missing credential is created beside a bare-star one", users: []fakeUser{ada},
			credentials: []fakeCredential{
				{"credential-1", appK, tokenType, "provider-other", subject, 0},
				{"credential-star", appK, tokenType, providerK, "*", 0},
			},
			want: zonesetup.TokenCredential{ID: "credential-new-1", Version: 2},
			wantPost: `{"application_id":"application-k","provider_id":"provider-k","type":"token",` +
				`"subject":"system:serviceaccount:agents:user-1","version":2}`,
		},
		{name: "a missing user is refused", users: []fakeUser{bob}, wantErr: zonesetup.ErrUserNotFound},
		{
			name: "a user without an identifier is refused", users: []fakeUser{{adaID, email, ""}},
			wantErr: zonesetup.ErrAPI,
		},
		{
			name:    "an email that differs in case is not found",
			users:   []fakeUser{{adaID, "Ada@Example.com", adaIdentifier}},
			wantErr: zonesetup.ErrUserNotFound,
		},
		{
			name: "two users are refused", users: []fakeUser{ada, {"user-3", email, "user-3"}},
			wantErr: zonesetup.ErrUserAmbiguous,
		},
		{
			name: "a wildcard credential for the provider is refused", users: []fakeUser{ada},
			credentials: []fakeCredential{
				{existingK, appK, tokenType, providerK, subject, 0},
				{"credential-any", appK, tokenType, providerK, "system:serviceaccount:agents:*", 0},
			},
			wantErr: zonesetup.ErrCredentialWildcard,
		},
		{
			name: "two credentials for the subject are refused", users: []fakeUser{ada},
			credentials: []fakeCredential{
				{existingK, appK, tokenType, providerK, subject, 0},
				{"credential-j", appK, tokenType, providerK, subject, 0},
			},
			wantErr: zonesetup.ErrAPI,
		},
		{
			name: "a credential of another application is refused", users: []fakeUser{ada},
			handlers: map[string]http.HandlerFunc{credentialsA: rawBody(`{"items":[` +
				`{"id":"credential-x","application_id":"application-other","type":"token",` +
				`"provider_id":"provider-k","subject":"system:serviceaccount:agents:user-1"}],` +
				`"pagination":{"after_cursor":""}}`)},
			wantErr: zonesetup.ErrAPI,
		},
		{
			// Without this check, every run against a zone that drops the
			// version replaces the credential.
			name: "a created credential that is not version 2 is refused", users: []fakeUser{ada},
			handlers: map[string]http.HandlerFunc{credentialsA: func(
				w http.ResponseWriter, r *http.Request,
			) {
				if r.Method == http.MethodGet {
					rawBody(`{"items":[],"pagination":{"after_cursor":""}}`)(w, r)
					return
				}
				rawBody(`{"id":"credential-v1","type":"token"}`)(w, r)
			}},
			wantErr: zonesetup.ErrAPI,
		},
		{
			name: "a create response without an id is refused", users: []fakeUser{ada},
			handlers: map[string]http.HandlerFunc{credentialsA: func(
				w http.ResponseWriter, r *http.Request,
			) {
				if r.Method == http.MethodGet {
					rawBody(`{"items":[],"pagination":{"after_cursor":""}}`)(w, r)
					return
				}
				rawBody(`{"type":"token"}`)(w, r)
			}},
			wantErr: zonesetup.ErrAPI,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeAPI{
				zones: []fakeItem{{zoneA, issuerA}}, users: tc.users, credentials: tc.credentials,
				handlers: tc.handlers,
			}
			session := connectZoneA(t, fake)
			var found zonesetup.TokenCredential
			user, err := session.FindUser(t.Context(), email)
			if err == nil {
				subject := zonesetup.ServiceAccountSubject("agents", user.ID)
				found, err = session.FindTokenCredential(t.Context(), appK, providerK, subject)
				if err == nil && found.ID == "" {
					found.ID, err = session.CreateTokenCredential(t.Context(), appK, providerK, subject)
					if err == nil {
						found.Version = zonesetup.TokenCredentialVersion
					}
				}
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if found != tc.want {
				t.Errorf("credential = %+v, want %+v", found, tc.want)
			}
			assertBodies(t, "POST", fake.posts, tc.wantPost)
		})
	}
}

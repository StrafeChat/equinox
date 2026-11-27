package connections

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/redistest"
)

type memRepo struct {
	mu       sync.Mutex
	rows     map[string]Connection
	claims   map[string]int64
	rechecks map[int]map[string]RecheckRef
	pages    map[int64]bool
}

func newMemRepo() *memRepo {
	return &memRepo{rows: map[string]Connection{}, claims: map[string]int64{}, rechecks: map[int]map[string]RecheckRef{}, pages: map[int64]bool{}}
}

func rowKey(userID int64, provider, ext string) string {
	return strings.Join([]string{itoa(userID), provider, ext}, "|")
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func (r *memRepo) List(_ context.Context, userID int64) ([]Connection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Connection
	for _, c := range r.rows {
		if c.UserID == userID {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider+out[i].ExternalID < out[j].Provider+out[j].ExternalID })
	return out, nil
}

func (r *memRepo) Get(_ context.Context, userID int64, provider, ext string) (*Connection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.rows[rowKey(userID, provider, ext)]
	if !ok {
		return nil, nil
	}
	return &c, nil
}

func (r *memRepo) Put(_ context.Context, c *Connection) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[rowKey(c.UserID, c.Provider, c.ExternalID)] = *c
	return nil
}

func (r *memRepo) Delete(_ context.Context, userID int64, provider, ext string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, rowKey(userID, provider, ext))
	return nil
}

func (r *memRepo) Claim(_ context.Context, provider, ext string, userID int64) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := provider + "|" + ext
	if holder, ok := r.claims[k]; ok {
		return holder, nil
	}
	r.claims[k] = userID
	return userID, nil
}

func (r *memRepo) Release(_ context.Context, provider, ext string, userID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := provider + "|" + ext
	if r.claims[k] == userID {
		delete(r.claims, k)
	}
	return nil
}

func (r *memRepo) AddRecheck(_ context.Context, bucket int, ref RecheckRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rechecks[bucket] == nil {
		r.rechecks[bucket] = map[string]RecheckRef{}
	}
	r.rechecks[bucket][rowKey(ref.UserID, ref.Provider, ref.ExternalID)] = ref
	return nil
}

func (r *memRepo) RemoveRecheck(_ context.Context, bucket int, ref RecheckRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rechecks[bucket], rowKey(ref.UserID, ref.Provider, ref.ExternalID))
	return nil
}

func (r *memRepo) RecheckBucket(_ context.Context, bucket int) ([]RecheckRef, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []RecheckRef
	for _, ref := range r.rechecks[bucket] {
		out = append(out, ref)
	}
	return out, nil
}

func (r *memRepo) PublicPage(_ context.Context, userID int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pages[userID], nil
}

func (r *memRepo) SetPublicPage(_ context.Context, userID int64, on bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pages[userID] = on
	return nil
}

func (r *memRepo) DeleteSettings(_ context.Context, userID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pages, userID)
	return nil
}

type memUsers map[int64]*auth.User

func (m memUsers) GetByID(_ context.Context, id int64) (*auth.User, error) { return m[id], nil }
func (m memUsers) GetByUsername(_ context.Context, name string) (*auth.User, error) {
	for _, u := range m {
		if !u.IsRemote() && strings.EqualFold(u.Username, name) {
			return u, nil
		}
	}
	return nil, nil
}

// The people: owner 1 (friend of 2, shares space 50 with 3), friend 2, spacemate 3, stranger
// 4, blocked 5 (owner blocked them), bot 6.
const (
	ownerID    = 1
	friendID   = 2
	spacemate  = 3
	strangerID = 4
	blockedID  = 5
	botID      = 6
)

func fixtureUsers() memUsers {
	return memUsers{
		ownerID:    {ID: ownerID, Username: "bryden", DisplayName: "Bryden", Relationships: []int64{friendID}, Spaces: []int64{50, 60}, Blocks: []int64{blockedID}},
		friendID:   {ID: friendID, Username: "fran", Relationships: []int64{ownerID}, Spaces: []int64{70}},
		spacemate:  {ID: spacemate, Username: "sam", Spaces: []int64{50}},
		strangerID: {ID: strangerID, Username: "stran"},
		blockedID:  {ID: blockedID, Username: "blocky", Spaces: []int64{50}},
		botID:      {ID: botID, Username: "ci-bot", Bot: true},
	}
}

// web is a fake internet: one TLS server that answers for every host (by r.Host), and fake DNS.
type web struct {
	mu     sync.Mutex
	srv    *httptest.Server
	hosts  map[string]http.HandlerFunc
	txt    map[string][]string
	hits   []string
	client *http.Client
}

func newWeb(t *testing.T) *web {
	t.Helper()
	w := &web{hosts: map[string]http.HandlerFunc{}, txt: map[string][]string{}}
	w.srv = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		h := w.hosts[r.Host]
		w.hits = append(w.hits, r.Method+" "+r.Host+r.URL.Path)
		w.mu.Unlock()
		if h == nil {
			http.NotFound(rw, r)
			return
		}
		h(rw, r)
	}))
	t.Cleanup(w.srv.Close)
	addr := w.srv.Listener.Addr().String()
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // a test server
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	w.client = &http.Client{Transport: tr, Timeout: 5 * time.Second}
	return w
}

func (w *web) handle(host string, h http.HandlerFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.hosts[host] = h
}

func (w *web) fetcher() *fetcher {
	return &fetcher{client: w.client, lookupTXT: func(_ context.Context, name string) ([]string, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if v, ok := w.txt[name]; ok {
			return v, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}}
}

type world struct {
	svc     *Service
	repo    *memRepo
	users   memUsers
	web     *web
	updates []int64
}

func newWorld(t *testing.T) *world {
	t.Helper()
	rdb, _ := redistest.New()
	w := &world{repo: newMemRepo(), users: fixtureUsers(), web: newWeb(t)}
	w.svc = NewService(w.repo, w.users, rdb, Config{WebURL: "https://chat.example", APIBase: "https://chat.example/api",
		GitHubClientID: "gh-id", GitHubClientSecret: "gh-secret", DiscordClientID: "dc-id", DiscordClientSecret: "dc-secret"})
	f := w.web.fetcher()
	w.svc.setProvider(domainProvider{f: f})
	w.svc.setProvider(fediverseProvider{f: f, webURL: "https://chat.example"})
	w.svc.setProvider(blueskyProvider{f: f, apiBase: "https://chat.example/api", plc: "https://plc.test.example"})
	w.svc.publish = func(_ context.Context, userID int64) { w.updates = append(w.updates, userID) }
	return w
}

func (w *world) user(id int64) *auth.User { return w.users[id] }

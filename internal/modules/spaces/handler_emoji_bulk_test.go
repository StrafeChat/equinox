package spaces

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// emojiRepo is the profile fixture with a space's emoji kept in memory.
type emojiRepo struct {
	*profileRepo
	writeMu sync.Mutex
	mu      sync.Mutex
	emojis  []SpaceEmoji
}

func (r *emojiRepo) ListEmojis(context.Context, int64) ([]SpaceEmoji, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SpaceEmoji(nil), r.emojis...), nil
}

func (r *emojiRepo) WithEmojiWrite(ctx context.Context, spaceID int64, write func(context.Context, []SpaceEmoji) error) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	list, err := r.ListEmojis(ctx, spaceID)
	if err != nil {
		return err
	}
	return write(ctx, list)
}

func (r *emojiRepo) CreateEmoji(_ context.Context, e *SpaceEmoji) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emojis = append(r.emojis, *e)
	return nil
}

// emojiNebula records what reached it: every stored key, and every deleted one.
type emojiNebula struct {
	mu      sync.Mutex
	puts    []string
	deletes []string
	failPut func(key string) bool
}

func (n *emojiNebula) server(t *testing.T) *config.Config {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := strings.TrimPrefix(req.URL.Path, "/v1/")
		_, _ = io.Copy(io.Discard, req.Body)
		n.mu.Lock()
		defer n.mu.Unlock()
		switch req.Method {
		case http.MethodPut:
			if n.failPut != nil && n.failPut(key) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			n.puts = append(n.puts, key)
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			n.deletes = append(n.deletes, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := &config.Config{}
	cfg.Nebula.BaseURL = srv.URL
	cfg.Nebula.PublicURL = "https://cdn.test"
	cfg.Nebula.UploadSecret = "secret"
	cfg.Nebula.EmojiMaxBytes = 16
	return cfg
}

func (n *emojiNebula) counts() (int, int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.puts), len(n.deletes)
}

type bulkPart struct {
	filename string
	content  []byte
}

// bulkBody builds the bulk form: one "file" part per item, then the names in order.
func bulkBody(t *testing.T, files []bulkPart, names []string) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range files {
		part, err := w.CreateFormFile("file", f.filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(f.content)
	}
	for _, n := range names {
		if err := w.WriteField("name", n); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, w.FormDataContentType()
}

type bulkResult struct {
	Index  int            `json:"index"`
	Name   string         `json:"name"`
	Status int            `json:"status"`
	Error  string         `json:"error"`
	Emoji  map[string]any `json:"emoji"`
}

type bulkResponse struct {
	Created int          `json:"created"`
	Results []bulkResult `json:"results"`
	Error   string       `json:"error"`
}

func setupEmojiBulk(t *testing.T) (*emojiRepo, *emojiNebula, *fiber.App, *int64) {
	t.Helper()
	r := &emojiRepo{profileRepo: profileFixture()}
	users := &profileUsers{users: map[int64]*auth.User{}}
	for uid := range r.members {
		users.users[uid] = &auth.User{ID: uid, Username: fmt.Sprintf("user%d", uid)}
	}
	neb := &emojiNebula{}
	cfg := neb.server(t)
	h := NewHandler(NewService(r, nil, users, nil, cfg), cfg)
	as := int64(pfAdmin)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(auth.LocalsKeyUser, users.users[as])
		return c.Next()
	})
	app.Post("/spaces/:id/emojis", h.PostEmoji)
	app.Post("/spaces/:id/emojis/bulk", h.PostEmojisBulk)
	return r, neb, app, &as
}

func postBulk(t *testing.T, app *fiber.App, files []bulkPart, names []string) (int, bulkResponse) {
	t.Helper()
	body, ctype := bulkBody(t, files, names)
	req := httptest.NewRequest(http.MethodPost, "/spaces/100/emojis/bulk", body)
	req.Header.Set("Content-Type", ctype)
	res, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out bulkResponse
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestPostEmojisBulk(t *testing.T) {
	png := []byte("png")

	t.Run("creates every valid item and reports each refusal in order", func(t *testing.T) {
		r, neb, app, _ := setupEmojiBulk(t)
		r.emojis = []SpaceEmoji{{SpaceID: pfSpace, ID: 1, Name: "Existing"}}
		files := []bulkPart{
			{"a.png", png},
			{"b.gif", []byte("gif")},
			{"c.png", png},                         // name already in the space (case-insensitive)
			{"d.png", png},                         // invalid name
			{"e.bmp", png},                         // unsupported type
			{"f.png", bytes.Repeat([]byte{1}, 17)}, // over the 16-byte test limit
			{"g.png", png},                         // repeats "party" from earlier in the batch
		}
		names := []string{"party", ":wave:", "existing", "x", "bmp_one", "big_one", "PARTY"}
		code, out := postBulk(t, app, files, names)
		if code != http.StatusOK {
			t.Fatalf("status %d %+v", code, out)
		}
		if out.Created != 2 || len(out.Results) != len(files) {
			t.Fatalf("created %d results %d: %+v", out.Created, len(out.Results), out.Results)
		}
		for i, res := range out.Results {
			if res.Index != i {
				t.Errorf("result %d has index %d", i, res.Index)
			}
		}
		if out.Results[0].Status != 201 || out.Results[0].Emoji["name"] != "party" || out.Results[0].Emoji["animated"] != false {
			t.Errorf("party: %+v", out.Results[0])
		}
		if out.Results[1].Status != 201 || out.Results[1].Name != "wave" || out.Results[1].Emoji["animated"] != true {
			t.Errorf("wave: %+v", out.Results[1])
		}
		want := []struct {
			status int
			err    string
		}{
			{400, ErrEmojiNameTaken.Error()},
			{400, ErrInvalidEmojiName.Error()},
			{400, "unsupported image type (use png, jpg, gif, or webp)"},
			{400, "emoji images must be under 0 KB"},
			{400, ErrEmojiNameTaken.Error()},
		}
		for i, w := range want {
			got := out.Results[i+2]
			if got.Status != w.status || got.Error != w.err || got.Emoji != nil {
				t.Errorf("item %d: %+v, want %d %q", i+2, got, w.status, w.err)
			}
		}
		// Only the two created ones reached Nebula; nothing had to be taken back.
		if puts, dels := neb.counts(); puts != 2 || dels != 0 {
			t.Errorf("puts %d deletes %d", puts, dels)
		}
		if len(r.emojis) != 3 {
			t.Errorf("space has %d emoji", len(r.emojis))
		}
		// One audit entry per created emoji, by the uploader.
		creates := 0
		for _, a := range r.audits {
			if a.ActionType == AuditEmojiCreate && a.UserID == pfAdmin {
				creates++
			}
		}
		if creates != 2 {
			t.Errorf("audit creates %d (%+v)", creates, r.audits)
		}
	})

	t.Run("stops at the space's free slots without uploading the rest", func(t *testing.T) {
		r, neb, app, _ := setupEmojiBulk(t)
		for i := 0; i < MaxEmojisPerSpace-2; i++ {
			r.emojis = append(r.emojis, SpaceEmoji{SpaceID: pfSpace, ID: int64(1000 + i), Name: fmt.Sprintf("e%d", i)})
		}
		files := []bulkPart{{"a.png", png}, {"b.png", png}, {"c.png", png}, {"d.png", png}}
		_, out := postBulk(t, app, files, []string{"one", "two", "three", "four"})
		if out.Created != 2 {
			t.Fatalf("created %d: %+v", out.Created, out.Results)
		}
		for _, res := range out.Results[2:] {
			if res.Error != ErrEmojiLimit.Error() {
				t.Errorf("past the limit: %+v", res)
			}
		}
		if puts, _ := neb.counts(); puts != 2 {
			t.Errorf("puts %d", puts)
		}
		if len(r.emojis) != MaxEmojisPerSpace {
			t.Errorf("space has %d emoji", len(r.emojis))
		}
	})

	t.Run("a Nebula failure fails that item only", func(t *testing.T) {
		_, neb, app, _ := setupEmojiBulk(t)
		calls := 0
		neb.failPut = func(string) bool { calls++; return calls == 1 }
		_, out := postBulk(t, app, []bulkPart{{"a.png", png}, {"b.png", png}}, []string{"first", "second"})
		if out.Created != 1 || out.Results[0].Status != http.StatusBadGateway || out.Results[1].Status != 201 {
			t.Errorf("%+v", out)
		}
	})

	t.Run("whole-request refusals", func(t *testing.T) {
		_, neb, app, as := setupEmojiBulk(t)
		eleven := make([]bulkPart, MaxEmojiBulkFiles+1)
		elevenNames := make([]string, MaxEmojiBulkFiles+1)
		for i := range eleven {
			eleven[i] = bulkPart{fmt.Sprintf("%d.png", i), png}
			elevenNames[i] = fmt.Sprintf("name_%d", i)
		}
		cases := []struct {
			label string
			files []bulkPart
			names []string
			code  int
			err   string
		}{
			{"no files", nil, []string{"a_a"}, 400, "missing file field"},
			{"too many", eleven, elevenNames, 400, "at most 10 images per request"},
			{"names out of step", []bulkPart{{"a.png", png}, {"b.png", png}}, []string{"only_one"}, 400, "every file needs a name, in the same order"},
		}
		for _, tc := range cases {
			code, out := postBulk(t, app, tc.files, tc.names)
			if code != tc.code || out.Error != tc.err {
				t.Errorf("%s: %d %+v", tc.label, code, out)
			}
		}
		// A member without Manage Emojis is refused before anything is read or stored.
		*as = pfPlain
		code, out := postBulk(t, app, []bulkPart{{"a.png", png}}, []string{"sneaky"})
		if code != http.StatusForbidden {
			t.Errorf("plain member: %d %+v", code, out)
		}
		if puts, _ := neb.counts(); puts != 0 {
			t.Errorf("puts %d", puts)
		}
	})
}

// The single route keeps its behaviour after sharing the upload path with the bulk one.
func TestPostEmojiSingle(t *testing.T) {
	r, neb, app, _ := setupEmojiBulk(t)
	post := func(filename, name string, content []byte) (int, map[string]any) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		part, _ := w.CreateFormFile("file", filename)
		_, _ = part.Write(content)
		_ = w.WriteField("name", name)
		_ = w.Close()
		req := httptest.NewRequest(http.MethodPost, "/spaces/100/emojis", &buf)
		req.Header.Set("Content-Type", w.FormDataContentType())
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	if code, out := post("blob.webp", "blob", []byte("webp")); code != http.StatusCreated || out["name"] != "blob" {
		t.Errorf("create: %d %v", code, out)
	}
	if code, out := post("blob2.png", "BLOB", []byte("png")); code != 400 || out["error"] != ErrEmojiNameTaken.Error() {
		t.Errorf("taken: %d %v", code, out)
	}
	if code, out := post("x.tiff", "tiff", []byte("x")); code != 400 || out["error"] != "unsupported image type (use png, jpg, gif, or webp)" {
		t.Errorf("type: %d %v", code, out)
	}
	// The refused duplicate's image was stored, then taken back.
	if puts, dels := neb.counts(); puts != 2 || dels != 1 || len(r.emojis) != 1 {
		t.Errorf("puts %d deletes %d emoji %d", puts, dels, len(r.emojis))
	}
}

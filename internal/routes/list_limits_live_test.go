package routes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/gofiber/fiber/v3"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/saved"
	"github.com/StrafeChat/equinox/internal/modules/scheduled"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// The handlers run as the space owner with readable messages. Only the
// affected tables live in the disposable keyspace.
type limitMessages struct{ *messages.Service }

func (limitMessages) CheckReadable(context.Context, int64, int64, int64) error { return nil }
func (limitMessages) CheckSend(context.Context, int64, int64, bool, []string) ([]messages.Attachment, error) {
	return nil, nil
}
func (limitMessages) HoldUploads(context.Context, int64, []messages.Attachment, time.Time) {}

type limitSpace struct{ spaces.Repository }

func (limitSpace) GetByID(_ context.Context, id int64) (*spaces.Space, error) {
	return &spaces.Space{ID: id, OwnerID: 1, EveryoneRoleID: 2}, nil
}
func (limitSpace) ListSpaceRoles(context.Context, int64) ([]spaces.SpaceRole, error) { return nil, nil }
func (limitSpace) InsertAuditEntry(context.Context, *spaces.SpaceAuditEntry) error   { return nil }

type limitEvents struct {
	limitSpace
	spaces.EventStore
}

func (limitEvents) MemberRoleIDs(context.Context, int64, int64) ([]int64, bool, error) {
	return nil, true, nil
}
func (limitEvents) GetRSVP(context.Context, int64, int64, int64) (*spaces.EventRSVP, error) {
	return nil, nil
}

type limitRooms struct{ rooms.Repository }

func (limitRooms) ListBySpace(context.Context, int64) ([]rooms.RoomBySpaceRow, error) {
	return nil, nil
}

type limitUsers struct{ auth.UserRepository }

func (limitUsers) GetByID(context.Context, int64) (*auth.User, error) { return &auth.User{ID: 3}, nil }

func TestLiveListLimits(t *testing.T) {
	addr := os.Getenv("LIMITS_TEST_SCYLLA")
	if addr == "" {
		t.Skip("set LIMITS_TEST_SCYLLA=host:port for the concurrent list limit tests")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	cfg := gocql.NewCluster(host)
	cfg.Port, err = strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeout = 10 * time.Second
	admin, err := gocqlx.WrapSession(cfg.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	cfg.Keyspace = fmt.Sprintf("equinox_limits_test_%d", time.Now().UnixNano())
	// Match the application's vnode keyspace. Scylla versions predating
	// tablets already use vnodes and reject the explicit option.
	create := "CREATE KEYSPACE " + cfg.Keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"
	err = admin.ExecStmt(create + " AND tablets = {'enabled':false}")
	if err != nil && strings.Contains(err.Error(), "Unknown property 'tablets'") {
		err = admin.ExecStmt(create)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer admin.ExecStmt("DROP KEYSPACE " + cfg.Keyspace)
	db, err := gocqlx.WrapSession(cfg.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		"CREATE TABLE space_events (space_id bigint,id bigint,creator_id bigint,title text,description text,start_at timestamp,end_at timestamp,timezone text,recurrence text,room_id bigint,location text,cover text,capacity int,on_discover boolean,going_count int,interested_count int,declined_count int,rsvp_rev int,created_at timestamp,updated_at timestamp,PRIMARY KEY(space_id,id))",
		"CREATE TABLE space_event_rsvps (space_id bigint,event_id bigint,user_id bigint,status text,remind_minutes int,answered_at timestamp,going_count int static,interested_count int static,declined_count int static,rev int static,PRIMARY KEY ((space_id,event_id),user_id))",
		"CREATE TABLE space_event_rsvps_by_user (user_id bigint,space_id bigint,event_id bigint,PRIMARY KEY(user_id,space_id,event_id))",
		"CREATE TABLE mirror_event_absences (space_id bigint,event_id bigint,revision_ms bigint,observed_at timestamp,terminal boolean,PRIMARY KEY(space_id,event_id))",
		"CREATE TABLE space_event_queue (bucket text,at timestamp,space_id bigint,event_id bigint,kind text,PRIMARY KEY(bucket,at,space_id,event_id,kind))",
		"CREATE TABLE applications (id bigint PRIMARY KEY,owner_id bigint,name text,description text,icon text,secret_hash text,bot_user_id bigint,bot_public boolean,redirect_uris list<text>,created_at timestamp,updated_at timestamp,install_permissions bigint,disclosure text,asks_changed_at timestamp)",
		"CREATE TABLE applications_by_owner (owner_id bigint,id bigint,created_at timestamp,PRIMARY KEY(owner_id,id))",
		"CREATE TABLE space_emoji (space_id bigint,id bigint,name text,image_hash text,url text,animated boolean,creator_id bigint,created_at timestamp,updated_at timestamp,PRIMARY KEY(space_id,id))",
		"CREATE TABLE space_emoji_by_id (id bigint PRIMARY KEY,space_id bigint,name text,url text,animated boolean)",
		"CREATE TABLE cluster_leases (name text PRIMARY KEY,owner_token text,generation bigint,lease_expires_at timestamp,updated_at timestamp)",
		"CREATE TABLE saved_messages (user_id bigint,message_id bigint,room_id bigint,saved_at timestamp,remind_at timestamp,reminded_at timestamp,PRIMARY KEY(user_id,message_id))",
		"CREATE TABLE saved_message_reminders (bucket text,remind_at timestamp,user_id bigint,message_id bigint,PRIMARY KEY(bucket,remind_at,user_id,message_id))",
		"CREATE TABLE scheduled_messages (user_id bigint,id bigint,room_id bigint,encrypted boolean,content text,reply_to_id bigint,reply_mention boolean,attachments text,send_at timestamp,created_at timestamp,state text,state_at timestamp,refusal text,rev int,PRIMARY KEY(user_id,id))",
		"CREATE TABLE scheduled_message_queue (bucket text,send_at timestamp,user_id bigint,id bigint,PRIMARY KEY(bucket,send_at,user_id,id))",
		"CREATE TABLE space_member_notes (space_id bigint,user_id bigint,id bigint,author_id bigint,note text,created_at timestamp,PRIMARY KEY(space_id,user_id,id))",
		"CREATE TABLE space_member_notes_by_user (user_id bigint,space_id bigint,PRIMARY KEY(user_id,space_id))",
	} {
		if err := db.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	var images atomic.Int32
	neb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodPut:
			images.Add(1)
			w.WriteHeader(201)
		case http.MethodDelete:
			images.Add(-1)
			w.WriteHeader(204)
		default:
			w.WriteHeader(405)
		}
	}))
	defer neb.Close()
	uploads := &config.Config{}
	uploads.Nebula.BaseURL = neb.URL
	uploads.Nebula.UploadSecret = "test"
	newAPI := func() *fiber.App {
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, &auth.User{ID: 1}); return c.Next() })
		app.Put("/saved/:room_id/:message_id", saved.NewHandler(saved.NewService(saved.NewStore(db), limitMessages{}, nil, "", ""), func(c fiber.Ctx, err error) error { return err }).Put)
		app.Post("/applications", applications.NewHandler(applications.NewService(applications.NewRepository(db), limitUsers{})).Create)
		app.Post("/scheduled", scheduled.NewHandler(scheduled.NewService(scheduled.NewStore(db), limitMessages{}, nil, nil, "", "")).Create)
		repo := spaces.NewRepository(db)
		svc := spaces.NewService(limitEvents{limitSpace{repo}, repo.(spaces.EventStore)}, limitRooms{}, limitUsers{}, nil, nil)
		handler := spaces.NewHandler(svc, uploads)
		app.Post("/spaces/:id/emojis", handler.PostEmoji)
		app.Patch("/spaces/:id/emojis/:emojiId", handler.PatchEmoji)
		app.Delete("/spaces/:id/emojis/:emojiId", handler.DeleteEmoji)
		app.Post("/spaces/:id/members/:userId/notes", handler.AddMemberNote)
		app.Post("/spaces/:id/events", handler.CreateEvent)
		app.Patch("/spaces/:id/events/:eventId", handler.PatchEvent)
		return app
	}
	due := time.Now().UTC().Add(time.Hour)
	body := fmt.Sprintf(`{"room_id":"7","plaintext":"test","send_at":%q}`, due.Format(time.RFC3339))
	event := fmt.Sprintf(`{"title":"Test","location":"Park","start_at":%q,"end_at":%q}`, due.Add(48*time.Hour).Format(time.RFC3339), due.Add(49*time.Hour).Format(time.RFC3339))
	reminder := fmt.Sprintf(`{"remind_at":%q}`, due.Format(time.RFC3339))
	for _, tc := range []struct {
		name, insert, where, method, path, body string
		limit, ok, full                         int
	}{
		{"saved", "INSERT INTO saved_messages (user_id,message_id,room_id) VALUES (1,?,7)", "saved_messages WHERE user_id=1", "PUT", "/saved/7/", reminder, saved.MaxItems, 200, 409},
		{"scheduled", "INSERT INTO scheduled_messages (user_id,id,room_id,rev) VALUES (1,?,7,1)", "scheduled_messages WHERE user_id=1", "POST", "/scheduled", body, scheduled.MaxItems, 201, 409},
		{"events", fmt.Sprintf("INSERT INTO space_events (space_id,id,start_at,end_at) VALUES (7,?,%d,%d)", due.UnixMilli(), due.Add(time.Hour).UnixMilli()), "space_events WHERE space_id=7", "POST", "/spaces/7/events", event, spaces.MaxUpcomingEvents, 201, 400},
		{"applications", "INSERT INTO applications_by_owner (owner_id,id) VALUES (1,?)", "applications_by_owner WHERE owner_id=1", "POST", "/applications", `{"name":"Test"}`, applications.MaxAppsPerUser, 201, 409},
		{"emoji", "INSERT INTO space_emoji (space_id,id,name) VALUES (7,?,'existing')", "space_emoji WHERE space_id=7", "POST", "/spaces/7/emojis", "", spaces.MaxEmojisPerSpace, 201, 400},
		{"notes", "INSERT INTO space_member_notes (space_id,user_id,id) VALUES (7,3,?)", "space_member_notes WHERE space_id=7 AND user_id=3", "POST", "/spaces/7/members/3/notes", `{"text":"test"}`, spaces.MaxMemberNotes, 201, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 1; i < tc.limit; i++ {
				if tc.name == "applications" {
					if err := db.Session.Query("INSERT INTO applications (id,owner_id,name) VALUES (?,1,'Test')", i).Exec(); err != nil {
						t.Fatal(err)
					}
				}
				if err := db.Session.Query(tc.insert, i).Exec(); err != nil {
					t.Fatal(err)
				}
			}
			start := make(chan struct{})
			results := make(chan int, 6)
			for i := range cap(results) {
				app := newAPI()
				path := tc.path
				if tc.name == "saved" {
					path += strconv.Itoa(1000 + i)
				}
				req := httptest.NewRequest(tc.method, path, strings.NewReader(tc.body))
				if tc.name == "emoji" {
					req = emojiRequest(t, path, fmt.Sprintf("smile%d", i))
				}
				go func() {
					<-start
					res, err := app.Test(req, fiber.TestConfig{Timeout: 15 * time.Second})
					if err != nil {
						t.Error(err)
						results <- 0
						return
					}
					res.Body.Close()
					results <- res.StatusCode
				}()
			}
			close(start)
			winners := 0
			for range cap(results) {
				if status := <-results; status == tc.ok {
					winners++
				} else if status != tc.full {
					t.Errorf("unexpected HTTP %d", status)
				}
			}
			var n int
			if err := db.Session.Query("SELECT count(*) FROM " + tc.where).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if tc.name == "saved" {
				// Setting a reminder on an existing item needs no extra slot.
				res, err := newAPI().Test(httptest.NewRequest("PUT", "/saved/7/1", strings.NewReader(reminder)))
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				if res.StatusCode != 200 {
					t.Errorf("edit at capacity: HTTP %d", res.StatusCode)
				}
			}
			// Only accepted requests should have enqueued work.
			if tc.name == "saved" || tc.name == "scheduled" || tc.name == "events" {
				table, want := "scheduled_message_queue", 1
				if tc.name == "saved" {
					table, want = "saved_message_reminders", 2
				}
				if tc.name == "events" {
					// All reminder times plus the eventual purge are still ahead.
					table, want = "space_event_queue", len(spaces.EventReminders)+1
				}
				var queued int
				if err := db.Session.Query("SELECT count(*) FROM " + table).Scan(&queued); err != nil || queued != want {
					t.Errorf("%s: got %d rows, want %d, error %v", table, queued, want, err)
				}
			}
			if tc.name == "applications" {
				var rows int
				if err := db.Session.Query("SELECT count(*) FROM applications").Scan(&rows); err != nil || rows != n {
					t.Errorf("applications: %d rows, %d owner entries, error %v", rows, n, err)
				}
			}
			if tc.name == "emoji" && images.Load() != 1 {
				t.Errorf("retained %d images, want 1", images.Load())
			}
			if winners != 1 || n != tc.limit {
				t.Errorf("last slot admitted %d requests, total %d, limit %d", winners, n, tc.limit)
			}
		})
	}
	t.Run("emoji-name", func(t *testing.T) {
		if err := db.ExecStmt("INSERT INTO space_emoji (space_id,id,name) VALUES (9,900,'first')"); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make(chan int, 2)
		for _, req := range []*http.Request{emojiRequest(t, "/spaces/9/emojis", "Wave"), httptest.NewRequest("PATCH", "/spaces/9/emojis/900", strings.NewReader(`{"name":"wave"}`))} {
			app := newAPI()
			go func() {
				<-start
				res, err := app.Test(req, fiber.TestConfig{Timeout: 15 * time.Second})
				if err != nil {
					t.Error(err)
					results <- 0
					return
				}
				res.Body.Close()
				results <- res.StatusCode
			}()
		}
		close(start)
		a, b := <-results, <-results
		if max(a, b) != 400 || (min(a, b) != 200 && min(a, b) != 201) {
			t.Errorf("create and rename returned %d and %d", a, b)
		}
		repo := spaces.NewRepository(db)
		list, err := repo.ListEmojis(t.Context(), 9)
		if err != nil {
			t.Fatal(err)
		}
		var match *spaces.SpaceEmoji
		for i := range list {
			if strings.EqualFold(list[i].Name, "wave") {
				if match != nil {
					t.Fatal("duplicate emoji name")
				}
				match = &list[i]
			}
		}
		if match == nil {
			t.Fatal("missing emoji")
		}
		if ref, err := repo.GetEmojiByID(t.Context(), match.ID); err != nil || ref == nil || ref.Name != match.Name {
			t.Fatalf("inconsistent lookup: %+v, %v", ref, err)
		}
		path := fmt.Sprintf("/spaces/9/emojis/%d", match.ID)
		for _, tc := range []struct {
			method string
			status int
		}{{"DELETE", 204}, {"PATCH", 404}} {
			res, err := newAPI().Test(httptest.NewRequest(tc.method, path, strings.NewReader(`{"name":"again"}`)), fiber.TestConfig{Timeout: 15 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != tc.status {
				t.Errorf("%s returned %d", tc.method, res.StatusCode)
			}
		}
		if ref, err := repo.GetEmojiByID(t.Context(), match.ID); err != nil || ref != nil {
			t.Errorf("lookup after deletion: %+v, %v", ref, err)
		}
	})
	t.Run("event withdrawal across replicas", func(t *testing.T) {
		const spaceID, eventID = 57, 14
		now := time.Now().UTC().Truncate(time.Millisecond)
		event := func() *spaces.SpaceEvent {
			return &spaces.SpaceEvent{SpaceID: spaceID, ID: eventID, Title: "Meet", Location: "Park", StartAt: now.Add(time.Hour), EndAt: now.Add(2 * time.Hour), CreatedAt: now, UpdatedAt: now}
		}
		service := func() *spaces.Service {
			return spaces.NewService(spaces.NewRepository(db), nil, nil, nil, &config.Config{})
		}
		store := spaces.NewRepository(db).(spaces.EventStore)
		ctx := t.Context()
		if err := service().ApplyMirrorEvent(ctx, event()); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make(chan error, 6)
		for i := range cap(results) {
			go func() {
				svc := service()
				<-start
				if i%2 == 0 {
					results <- svc.WithdrawMirrorEvent(ctx, spaceID, eventID, now, true)
				} else {
					results <- svc.ApplyMirrorEvent(ctx, event())
				}
			}()
		}
		close(start)
		for range cap(results) {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		ok, err := service().ApplyMirrorEventAt(ctx, event(), now.Add(time.Hour))
		if ok || err != nil {
			t.Fatalf("fresh replica accepted a stale snapshot: %v, %v", ok, err)
		}
		if got, err := store.GetEvent(ctx, spaceID, eventID); got != nil || err != nil {
			t.Fatalf("deleted event: %+v, %v", got, err)
		}
	})
	t.Run("capacity", func(t *testing.T) {
		store := spaces.NewRepository(db).(spaces.EventStore)
		e := &spaces.SpaceEvent{SpaceID: 9, ID: 3, CreatorID: 1, Title: "Lunch", Location: "Park", StartAt: due, EndAt: due.Add(time.Hour), Timezone: "UTC", CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := store.InsertEvent(t.Context(), e); err != nil {
			t.Fatal(err)
		}
		// Leave the display counts stale, as between the RSVP and its publication.
		going := func(user int64) error {
			_, err := store.PutRSVP(t.Context(), &spaces.EventRSVP{SpaceID: 9, EventID: 3, UserID: user, Status: spaces.RSVPGoing, AnsweredAt: time.Now()}, true)
			return err
		}
		if err := going(2); err != nil {
			t.Fatal(err)
		}
		app := newAPI()
		patch := func(n int) int {
			res, err := app.Test(httptest.NewRequest("PATCH", "/spaces/9/events/3", strings.NewReader(fmt.Sprintf(`{"capacity":%d}`, n))), fiber.TestConfig{Timeout: 15 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			return res.StatusCode
		}
		answer := make(chan error, 1)
		go func() { answer <- going(3) }()
		code, err := patch(1), <-answer
		switch {
		case code == 200 && errors.Is(err, spaces.ErrEventFull):
			if patch(0) != 200 || going(3) != nil {
				t.Fatal("could not reopen the event")
			}
		case code == 409 && err == nil:
		default:
			t.Fatalf("capacity edit HTTP %d, second RSVP %v", code, err)
		}
		if patch(1) != 409 || patch(2) != 200 || patch(0) != 200 {
			t.Fatal("must allow exactly the current attendance or unlimited, never less")
		}
	})
	t.Run("edits", func(t *testing.T) {
		store := spaces.NewRepository(db).(spaces.EventStore)
		e := &spaces.SpaceEvent{SpaceID: 8, ID: 2, CreatorID: 1, Title: "Picnic", Location: "Park", StartAt: due, EndAt: due.Add(time.Hour), Timezone: "UTC", CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := store.InsertEvent(t.Context(), e); err != nil {
			t.Fatal(err)
		}
		edits := []string{`{"title":"Lunch"}`, `{"description":"Bring snacks"}`, `{"location":"Beach"}`, `{"capacity":30}`}
		start := make(chan struct{})
		done := make(chan struct{}, len(edits))
		for _, body := range edits {
			app := newAPI()
			go func() {
				defer func() { done <- struct{}{} }()
				<-start
				res, err := app.Test(httptest.NewRequest("PATCH", "/spaces/8/events/2", strings.NewReader(body)), fiber.TestConfig{Timeout: 15 * time.Second})
				if err != nil {
					t.Error(err)
					return
				}
				res.Body.Close()
				if res.StatusCode != 200 {
					t.Errorf("edit %s: HTTP %d", body, res.StatusCode)
				}
			}()
		}
		close(start)
		for range edits {
			<-done
		}
		got, err := store.GetEvent(t.Context(), 8, 2)
		if err != nil || got == nil {
			t.Fatalf("read edited event: %v", err)
		}
		if got.Title != "Lunch" || got.Description != "Bring snacks" || got.Location != "Beach" || got.Capacity != 30 {
			t.Errorf("lost concurrent edits: %+v", got)
		}
	})
	// Every writer releases its lease, including quota rejections.
	var leases int
	if err := db.Session.Query("SELECT count(*) FROM cluster_leases").Scan(&leases); err != nil || leases != 0 {
		t.Errorf("remaining leases: %d, error %v", leases, err)
	}
}

func emojiRequest(t *testing.T, path, name string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	if err := form.WriteField("name", name); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("file", "emoji.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("test")); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", path, &buf)
	req.Header.Set("Content-Type", form.FormDataContentType())
	return req
}

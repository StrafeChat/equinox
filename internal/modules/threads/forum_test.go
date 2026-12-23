package threads

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

const testForum = 300

// forumRooms is fakeRooms with what a forum needs: the space's room list, post writes.
type forumRooms struct{ *fakeRooms }

func (f forumRooms) ListBySpace(_ context.Context, spaceID int64) ([]rooms.RoomBySpaceRow, error) {
	var out []rooms.RoomBySpaceRow
	for _, r := range f.byID {
		if r.SpaceID != nil && *r.SpaceID == spaceID {
			out = append(out, rooms.RoomBySpaceRow{SpaceID: spaceID, RoomID: r.ID})
		}
	}
	return out, nil
}

func (f forumRooms) GetByIDs(_ context.Context, ids []int64) ([]*rooms.Room, error) {
	var out []*rooms.Room
	for _, i := range ids {
		if r := f.byID[i]; r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f forumRooms) UpdatePost(_ context.Context, roomID int64, p *rooms.PostInfo) error {
	cp := *p
	f.byID[roomID].Post = &cp
	return nil
}

type forumMsgs struct {
	messages.Repository
	first map[int64]messages.Message
}

func (m forumMsgs) ListAfter(_ context.Context, roomID, _ int64, _ int) ([]messages.Message, error) {
	if msg, ok := m.first[roomID]; ok {
		return []messages.Message{msg}, nil
	}
	return nil, nil
}

func (forumMsgs) ListReactions(context.Context, int64, int64) ([]messages.Reaction, error) {
	return []messages.Reaction{{Emoji: "👍", UserID: 1}, {Emoji: "👍", UserID: 2}}, nil
}

func forumWorld(t *testing.T, settings *rooms.ForumSettings) (*Service, forumRooms, *[]string) {
	t.Helper()
	events := &[]string{}
	space := int64(testSpace)
	base := &fakeRooms{byID: map[int64]*rooms.Room{
		testForum: {ID: testForum, Type: rooms.TypeForum, SpaceID: &space, Forum: settings},
	}, events: events}
	repo := forumRooms{base}
	spaceSvc := spaces.NewService(fakeSpaces{}, repo, nil, nil, nil)
	spaceSvc.SetFederator(&relaySpy{events: events})
	notify := func(_ context.Context, _ int64, _ []int64, eventType, _ string) (int64, error) {
		*events = append(*events, "notice "+eventType)
		return 1, nil
	}
	msgs := forumMsgs{first: map[int64]messages.Message{}}
	return NewService(repo, msgs, spaceSvc, nil, nil, nil, notify), repo, events
}

var (
	tagQ   = rooms.ForumTag{ID: 11, Name: "Question"}
	tagMod = rooms.ForumTag{ID: 12, Name: "Solved", Moderated: true}
)

func ids(v ...int64) []string {
	out := make([]string, 0, len(v))
	for _, x := range v {
		out = append(out, strconv.FormatInt(x, 10))
	}
	return out
}

func TestCheckPostTags(t *testing.T) {
	forum := &rooms.ForumSettings{Tags: []rooms.ForumTag{tagQ, tagMod}, RequireTag: true}
	cases := []struct {
		name          string
		current, next []int64
		moderator     bool
		want          error
	}{
		{"one tag", nil, []int64{11}, false, nil},
		{"required", nil, nil, false, ErrTagRequired},
		{"unknown", nil, []int64{99}, false, ErrUnknownTag},
		{"moderated by a member", nil, []int64{12}, false, ErrModeratedTag},
		{"moderated by a moderator", nil, []int64{12}, true, nil},
		{"a member keeps a moderated tag", []int64{11, 12}, []int64{12}, false, nil},
		{"a member removes a moderated tag", []int64{11, 12}, []int64{11}, false, ErrModeratedTag},
		{"too many", nil, []int64{11, 12, 13, 14, 15, 16}, true, ErrTooManyPostTags},
	}
	for _, c := range cases {
		if err := checkPostTags(forum, c.current, c.next, c.moderator); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

func TestCreatePost(t *testing.T) {
	ctx := context.Background()
	s, repo, events := forumWorld(t, &rooms.ForumSettings{Tags: []rooms.ForumTag{tagQ, tagMod}, RequireTag: true})
	if _, err := s.CreatePost(ctx, 1, testForum, PostInput{Name: "help"}); !errors.Is(err, ErrTagRequired) {
		t.Fatalf("untagged post: %v", err)
	}
	post, err := s.CreatePost(ctx, 1, testForum, PostInput{Name: "  help  ", Tags: ids(11, 11, 12)})
	if err != nil {
		t.Fatal(err)
	}
	r := repo.byID[post.Room.ID]
	if r.Type != rooms.TypeThread || *r.ParentID != testForum || !r.IsForumPost() || r.Name != "help" {
		t.Fatalf("post room %+v", r)
	}
	if len(r.Post.Tags) != 2 || r.ThreadAutoArchiveMin != DefaultPostAutoArchiveMin || r.ThreadIsPrivate() {
		t.Fatalf("post %+v tags %v", r, r.Post.Tags)
	}
	// A forum has no messages of its own: no "started a thread" notice.
	for _, e := range *events {
		if e == "notice "+SystemThreadCreated {
			t.Fatal("a notice was posted in the forum")
		}
	}
	if _, err := s.CreatePost(ctx, 1, testForum, PostInput{Name: "x", Tags: ids(99)}); !errors.Is(err, ErrUnknownTag) {
		t.Fatalf("unknown tag: %v", err)
	}
	// A text room is not a forum, and the plain thread routes don't make posts.
	space := int64(testSpace)
	repo.byID[testChannel] = &rooms.Room{ID: testChannel, Type: rooms.TypeSpaceText, SpaceID: &space}
	if _, err := s.CreatePost(ctx, 1, testChannel, PostInput{Name: "x"}); !errors.Is(err, ErrNotForum) {
		t.Fatalf("post in a text room: %v", err)
	}
	if _, err := s.Create(ctx, 1, testForum, CreateInput{Name: "x"}); !errors.Is(err, ErrNotTextChannel) {
		t.Fatalf("plain thread in a forum: %v", err)
	}
}

func TestOnePinnedPostAndArchivingUnpins(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := forumWorld(t, &rooms.ForumSettings{Tags: []rooms.ForumTag{tagQ}})
	a, _ := s.CreatePost(ctx, 1, testForum, PostInput{Name: "a"})
	b, _ := s.CreatePost(ctx, 1, testForum, PostInput{Name: "b"})
	yes, no := true, false
	if _, err := s.Update(ctx, 1, a.Room.ID, UpdateInput{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, 1, b.Room.ID, UpdateInput{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}
	if repo.byID[a.Room.ID].Post.Pinned || !repo.byID[b.Room.ID].Post.Pinned {
		t.Fatal("pinning b must unpin a")
	}
	tags := ids(11)
	if _, err := s.Update(ctx, 1, b.Room.ID, UpdateInput{Tags: &tags, Archived: &yes}); err != nil {
		t.Fatal(err)
	}
	if got := repo.byID[b.Room.ID].Post; got.Pinned || len(got.Tags) != 1 {
		t.Fatalf("archived post %+v", got)
	}
	_ = no
	// Tags and pins are for posts only.
	space, parent := int64(testSpace), int64(testChannel)
	repo.byID[testThread] = &rooms.Room{ID: testThread, Type: rooms.TypeThread, SpaceID: &space, ParentID: &parent}
	repo.byID[testChannel] = &rooms.Room{ID: testChannel, Type: rooms.TypeSpaceText, SpaceID: &space}
	if _, err := s.Update(ctx, 1, testThread, UpdateInput{Pinned: &yes}); !errors.Is(err, ErrNotPost) {
		t.Fatalf("pin a plain thread: %v", err)
	}
}

func TestListPosts(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := forumWorld(t, &rooms.ForumSettings{Tags: []rooms.ForumTag{tagQ}})
	old, _ := s.CreatePost(ctx, 1, testForum, PostInput{Name: "old question", Tags: ids(11)})
	mid, _ := s.CreatePost(ctx, 1, testForum, PostInput{Name: "middle"})
	recent, _ := s.CreatePost(ctx, 1, testForum, PostInput{Name: "recent"})
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, p := range []*Thread{old, mid, recent} {
		at := base.Add(time.Duration(i) * time.Hour)
		repo.byID[p.Room.ID].CreatedAt = at
		repo.byID[p.Room.ID].ThreadLastActiveAt = &at
	}
	// Activity puts the oldest post on top; creation order does not.
	late := base.Add(10 * time.Hour)
	repo.byID[old.Room.ID].ThreadLastActiveAt = &late
	s.msgs.(forumMsgs).first[old.Room.ID] = messages.Message{ID: 900, SenderID: 1, Plaintext: "how do I…"}

	names := func(in ListPostsInput) []string {
		list, _, err := s.ListPosts(ctx, 1, testForum, in)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range list {
			out = append(out, p.Thread.Room.Name)
		}
		return out
	}
	if got := names(ListPostsInput{}); len(got) != 3 || got[0] != "old question" || got[1] != "recent" {
		t.Fatalf("by activity %v", got)
	}
	if got := names(ListPostsInput{Sort: rooms.ForumSortCreation}); got[0] != "recent" || got[2] != "old question" {
		t.Fatalf("by creation %v", got)
	}
	if got := names(ListPostsInput{Tags: []int64{11}}); len(got) != 1 || got[0] != "old question" {
		t.Fatalf("by tag %v", got)
	}
	if got := names(ListPostsInput{Query: "MIDD"}); len(got) != 1 || got[0] != "middle" {
		t.Fatalf("by title %v", got)
	}
	if got := names(ListPostsInput{Limit: 1, Before: old.Room.ID}); len(got) != 1 || got[0] != "recent" {
		t.Fatalf("second page %v", got)
	}
	// The pinned post leads, whatever the order.
	yes := true
	if _, err := s.Update(ctx, 1, mid.Room.ID, UpdateInput{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}
	if got := names(ListPostsInput{}); got[0] != "middle" {
		t.Fatalf("pinned first %v", got)
	}
	list, _, _ := s.ListPosts(ctx, 1, testForum, ListPostsInput{Tags: []int64{11}})
	if p := list[0].Preview; p == nil || p.Message.ID != 900 || len(p.Reactions) != 1 || p.Reactions[0].Count != 2 || !p.Reactions[0].Me {
		t.Fatalf("preview %+v", list[0].Preview)
	}
	if got := names(ListPostsInput{Archived: true}); len(got) != 0 {
		t.Fatalf("archived %v", got)
	}
}

func TestPostsAfterArchivedCursor(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := forumWorld(t, &rooms.ForumSettings{})
	var posts []*rooms.Room
	for i, name := range []string{"first", "second", "third"} {
		p, err := s.CreatePost(ctx, 1, testForum, PostInput{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		r := repo.byID[p.Room.ID]
		at := time.Unix(100-int64(i), 0)
		r.ThreadLastActiveAt = &at
		posts = append(posts, r)
	}
	yes := true
	posts[1].ThreadArchived = &yes
	page, more, err := s.ListPosts(ctx, 1, testForum, ListPostsInput{Before: posts[1].ID, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].Thread.Room.ID != posts[2].ID || more {
		t.Fatalf("after archiving second, got %v, more=%t", page, more)
	}
}

func TestPostCursorHTTP(t *testing.T) {
	for _, query := range []string{"sort=activity", "sort=creation", "archived=true"} {
		t.Run(query, func(t *testing.T) {
			s, repo, _ := forumWorld(t, &rooms.ForumSettings{})
			at := time.Unix(100, 123)
			yes := true
			for _, name := range []string{"last", "second", "first"} {
				p, err := s.CreatePost(context.Background(), 1, testForum, PostInput{Name: name})
				if err != nil {
					t.Fatal(err)
				}
				r := repo.byID[p.Room.ID]
				r.ThreadLastActiveAt = &at
				r.CreatedAt = at
				if query == "archived=true" {
					r.ThreadArchived = &yes
					r.ThreadArchivedAt = &at
				}
			}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { c.Locals(auth.LocalsKeyUser, &auth.User{ID: 1}); return c.Next() })
			app.Get("/rooms/:id/posts", NewHandler(s).ListPosts)
			get := func(before string, status int) (string, string) {
				t.Helper()
				res, err := app.Test(httptest.NewRequest("GET", "/rooms/300/posts?limit=1&"+query+"&before="+url.QueryEscape(before), nil))
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != status {
					t.Fatalf("status %d want %d", res.StatusCode, status)
				}
				if status != 200 {
					return "", ""
				}
				var page struct {
					Posts []struct{ ID, Name string }
					More  bool   `json:"has_more"`
					Next  string `json:"next_before"`
				}
				if err := json.NewDecoder(res.Body).Decode(&page); err != nil {
					t.Fatal(err)
				}
				if len(page.Posts) != 1 || page.More != (page.Next != "") {
					t.Fatalf("bad page %+v", page)
				}
				if page.Posts[0].Name == "second" {
					id, err := strconv.ParseInt(page.Posts[0].ID, 10, 64)
					if err != nil {
						t.Fatal(err)
					}
					delete(repo.byID, id)
				}
				return page.Posts[0].Name, page.Next
			}
			before := ""
			for _, want := range []string{"first", "second", "last"} {
				name, next := get(before, 200)
				if name != want || (next == "") != (want == "last") {
					t.Fatalf("got %q, next %q, want %q", name, next, want)
				}
				before = next
			}
			get("1,false,broken", 400)
		})
	}
}

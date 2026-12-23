package threads

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Forum posts (Discord's forum channels). A post is a public thread whose parent is a forum
// room (rooms.TypeForum); its body is the thread's first message, sent like any other
// message right after the post is created, so attachments, mentions and automod all work as
// they do everywhere else. What is the post's own - the tags it applies and whether it is
// pinned - is rooms.Room.Post.
//
// Creating a post needs Send Messages in the forum (Discord's "Create Posts"); replying in
// one is Send Messages in Threads, as in any thread. A post's tags are the creator's or a
// thread moderator's (Manage Threads) to change, except moderated tags, which only a
// moderator applies or removes. One post per forum is pinned; archiving a post unpins it.

// DefaultPostAutoArchiveMin is how long a forum post stays active without activity unless
// asked otherwise (Discord's three days).
const DefaultPostAutoArchiveMin = 4320

var (
	ErrNotForum        = errors.New("that room is not a forum")
	ErrTagRequired     = errors.New("this forum needs every post to have at least one tag")
	ErrTooManyPostTags = errors.New("a post can have at most 5 tags")
	ErrUnknownTag      = errors.New("that tag is not one this forum offers")
	ErrModeratedTag    = errors.New("only moderators can apply or remove that tag")
	ErrNotPost         = errors.New("that thread is not a forum post")
)

// PostInput is POST /rooms/:id/posts.
type PostInput struct {
	Name               string   `json:"name"`
	Tags               []string `json:"applied_tags"`
	AutoArchiveMinutes int      `json:"auto_archive_minutes"`
}

// PostPreview is a post's first message as the forum lists it.
type PostPreview struct {
	Message   *messages.Message
	Reactions []messages.ReactionSummary
}

// Post is one post in a forum listing.
type Post struct {
	Thread  Thread
	Preview *PostPreview
}

func (s *Service) loadForum(ctx context.Context, roomID int64) (*rooms.Room, error) {
	r, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if r == nil || r.SpaceID == nil {
		return nil, ErrNotFound
	}
	if r.Type != rooms.TypeForum {
		return nil, ErrNotForum
	}
	return r, nil
}

// parseTagIDs reads a post's tags as the client sent them, without duplicates.
func parseTagIDs(raw []string) ([]int64, error) {
	out := make([]int64, 0, len(raw))
	seen := map[int64]bool{}
	for _, s := range raw {
		v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || v <= 0 {
			return nil, ErrUnknownTag
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out, nil
}

// checkPostTags is whether `next` may replace `current` on a post of `forum`: every tag one
// the forum offers, at most MaxPostTags, at least one where the forum asks for it, and no
// moderated tag added or removed by someone who is not a moderator.
func checkPostTags(forum *rooms.ForumSettings, current, next []int64, moderator bool) error {
	if len(next) > rooms.MaxPostTags {
		return ErrTooManyPostTags
	}
	if forum != nil && forum.RequireTag && len(next) == 0 {
		return ErrTagRequired
	}
	in := func(list []int64, v int64) bool {
		for _, x := range list {
			if x == v {
				return true
			}
		}
		return false
	}
	for _, t := range next {
		tag, ok := forum.Tag(t)
		if !ok {
			return ErrUnknownTag
		}
		if tag.Moderated && !moderator && !in(current, t) {
			return ErrModeratedTag
		}
	}
	for _, t := range current {
		// A tag the forum no longer offers can always go.
		if tag, ok := forum.Tag(t); ok && tag.Moderated && !moderator && !in(next, t) {
			return ErrModeratedTag
		}
	}
	return nil
}

// CreatePost starts a post in a forum. The client sends the post's body as the thread's first
// message straight after.
func (s *Service) CreatePost(ctx context.Context, actorID, forumID int64, in PostInput) (*Thread, error) {
	forum, err := s.loadForum(ctx, forumID)
	if err != nil {
		return nil, err
	}
	if err := s.assertLocal(ctx, *forum.SpaceID); err != nil {
		return nil, err
	}
	p, err := s.viewerPerms(ctx, actorID, forum)
	if err != nil {
		return nil, err
	}
	if !permissions.Has(p, permissions.PermSendMessages) {
		return nil, ErrMissingPerm
	}
	tags, err := parseTagIDs(in.Tags)
	if err != nil {
		return nil, err
	}
	if err := checkPostTags(forum.Forum, nil, tags, permissions.Has(p, permissions.PermManageThreads)); err != nil {
		return nil, err
	}
	// A forum's slowmode is how often one member may start a post (Discord's rule), with the
	// same exemptions as message slowmode.
	if forum.SlowmodeSeconds > 0 && s.redis != nil &&
		!permissions.Has(p, permissions.PermManageMessages) && !permissions.Has(p, permissions.PermManageRooms) && !permissions.Has(p, permissions.PermManageThreads) {
		key := "slowmode:post:" + strconv.FormatInt(actorID, 10) + ":" + strconv.FormatInt(forumID, 10)
		if ok, err := s.redis.SetNX(ctx, key, "1", time.Duration(forum.SlowmodeSeconds)*time.Second).Result(); err == nil && !ok {
			return nil, ErrSlowmode
		}
	}
	if in.AutoArchiveMinutes == 0 {
		in.AutoArchiveMinutes = DefaultPostAutoArchiveMin
	}
	return s.create(ctx, actorID, forum, id.Next(), CreateInput{
		Name: in.Name, AutoArchiveMinutes: in.AutoArchiveMinutes, post: &rooms.PostInfo{Tags: tags},
	}, false, nil)
}

// updatePost applies a post's tag and pin changes (part of Update). It returns whether
// anything changed.
func (s *Service) updatePost(ctx context.Context, room *rooms.Room, in UpdateInput, mgr, creator bool) (bool, error) {
	if in.Tags == nil && in.Pinned == nil {
		return false, nil
	}
	if !room.IsForumPost() || room.ParentID == nil {
		return false, ErrNotPost
	}
	forum, err := s.loadForum(ctx, *room.ParentID)
	if err != nil {
		return false, err
	}
	next := rooms.PostInfo{Tags: room.Post.Tags, Pinned: room.Post.Pinned}
	if in.Tags != nil {
		if !mgr && !creator {
			return false, ErrMissingPerm
		}
		tags, err := parseTagIDs(*in.Tags)
		if err != nil {
			return false, err
		}
		if err := checkPostTags(forum.Forum, room.Post.Tags, tags, mgr); err != nil {
			return false, err
		}
		next.Tags = tags
	}
	if in.Pinned != nil {
		if !mgr {
			return false, ErrMissingPerm
		}
		next.Pinned = *in.Pinned
	}
	if equalPost(room.Post, &next) {
		return false, nil
	}
	if next.Pinned && !room.Post.Pinned {
		s.unpinOthers(ctx, room)
	}
	if err := s.rooms.UpdatePost(ctx, room.ID, &next); err != nil {
		return false, err
	}
	return true, nil
}

func equalPost(a, b *rooms.PostInfo) bool {
	if a.Pinned != b.Pinned || len(a.Tags) != len(b.Tags) {
		return false
	}
	for i := range a.Tags {
		if a.Tags[i] != b.Tags[i] {
			return false
		}
	}
	return true
}

// unpinOthers unpins whichever other post of the same forum is pinned (one per forum).
func (s *Service) unpinOthers(ctx context.Context, post *rooms.Room) {
	all, _, err := s.spaces.SpaceRoomsWithOverrides(ctx, *post.SpaceID)
	if err != nil {
		return
	}
	for _, r := range all {
		if r.ID == post.ID || !r.IsForumPost() || r.ParentID == nil || *r.ParentID != *post.ParentID || !r.Post.Pinned {
			continue
		}
		s.setPinned(ctx, r, false)
	}
}

// setPinned writes a post's pin and tells everyone who can see it.
func (s *Service) setPinned(ctx context.Context, r *rooms.Room, pinned bool) {
	info := rooms.PostInfo{Tags: r.Post.Tags, Pinned: pinned}
	if err := s.rooms.UpdatePost(ctx, r.ID, &info); err != nil {
		return
	}
	r.Post = &info
	if t, err := s.thread(ctx, 0, r); err == nil {
		s.publish(ctx, r, "THREAD_UPDATE", s.threadJSON(t))
		s.spaces.FedRoomChanged(ctx, *r.SpaceID, r.ID, false)
	}
}

// ---- listing ----------------------------------------------------------------------------

// ListPostsInput is GET /rooms/:id/posts.
type ListPostsInput struct {
	Archived bool
	// Sort is rooms.ForumSortLatestActivity or rooms.ForumSortCreation (active posts only;
	// archived ones come most recently archived first).
	Sort int
	// Before is the last post ID for older clients. New clients return its full sort position.
	Before int64
	cursor *postPosition
	// Tags keeps posts with any of these tags.
	Tags  []int64
	Query string
	Limit int
}

// A position survives the post being archived, deleted or moved by a reply.
// The ID breaks ties between posts with the same timestamp.
type postPosition struct {
	pinned bool
	at     time.Time
	id     int64
}

func (in ListPostsInput) position(r *rooms.Room) postPosition {
	at := lastActive(r)
	if in.Archived {
		at = archivedAt(r)
	} else if in.Sort == rooms.ForumSortCreation {
		at = r.CreatedAt
	}
	return postPosition{!in.Archived && r.Post.Pinned, at, r.ID}
}

func (p postPosition) precedes(q postPosition) bool {
	if p.pinned != q.pinned {
		return p.pinned
	}
	if !p.at.Equal(q.at) {
		return p.at.After(q.at)
	}
	return p.id > q.id
}

// ListPosts is a page of a forum's posts as the viewer sees them, each with its first message.
// The pinned post leads the first page of active posts, whatever the order.
func (s *Service) ListPosts(ctx context.Context, userID, forumID int64, in ListPostsInput) ([]Post, bool, error) {
	forum, err := s.loadForum(ctx, forumID)
	if err != nil {
		return nil, false, err
	}
	p, err := s.viewerPerms(ctx, userID, forum)
	if err != nil {
		return nil, false, err
	}
	if !permissions.Has(p, permissions.PermReadMessageHistory) {
		return nil, false, ErrMissingPerm
	}
	all, _, err := s.spaces.SpaceRoomsWithOverrides(ctx, *forum.SpaceID)
	if err != nil {
		return nil, false, err
	}
	query := strings.ToLower(strings.TrimSpace(in.Query))
	wantTag := func(r *rooms.Room) bool {
		if len(in.Tags) == 0 {
			return true
		}
		for _, t := range in.Tags {
			if r.Post.HasTag(t) {
				return true
			}
		}
		return false
	}
	var list []*rooms.Room
	for _, r := range all {
		if !r.IsForumPost() || r.ParentID == nil || *r.ParentID != forumID {
			continue
		}
		// Resolve a legacy ID before filtering, even if the post just left this list.
		if in.Before != 0 && r.ID == in.Before {
			pos := in.position(r)
			in.cursor = &pos
		}
		// An unpinned post may now sort below its own cursor.
		if in.cursor != nil && r.ID == in.cursor.id {
			continue
		}
		if r.ThreadIsArchived() != in.Archived || !wantTag(r) || (query != "" && !strings.Contains(strings.ToLower(r.Name), query)) {
			continue
		}
		list = append(list, r)
	}
	if in.Before != 0 && in.cursor == nil {
		// The old ID alone cannot place a deleted post. Never repeat page one.
		return []Post{}, false, nil
	}
	sort.Slice(list, func(i, j int) bool {
		return in.position(list[i]).precedes(in.position(list[j]))
	})
	if in.cursor != nil {
		start := sort.Search(len(list), func(i int) bool {
			return in.cursor.precedes(in.position(list[i]))
		})
		list = list[start:]
	}
	limit := in.Limit
	if limit <= 0 || limit > 50 {
		limit = 25
	}
	hasMore := len(list) > limit
	if hasMore {
		list = list[:limit]
	}
	threads, err := s.threads(ctx, userID, list)
	if err != nil {
		return nil, false, err
	}
	out := make([]Post, 0, len(threads))
	for _, t := range threads {
		out = append(out, Post{Thread: t, Preview: s.postPreview(ctx, userID, t.Room.ID)})
	}
	return out, hasMore, nil
}

// postPreview is a post's first message and its reactions (nil until the body is sent).
func (s *Service) postPreview(ctx context.Context, userID, threadID int64) *PostPreview {
	list, err := s.msgs.ListAfter(ctx, threadID, 0, 1)
	if err != nil || len(list) == 0 {
		return nil
	}
	m := list[0]
	if m.DeletedAt != nil && !m.DeletedAt.IsZero() {
		return nil
	}
	if utf8.RuneCountInString(m.Plaintext) > previewRunes {
		m.Plaintext = string([]rune(m.Plaintext)[:previewRunes])
	}
	preview := &PostPreview{Message: &m}
	if rows, err := s.msgs.ListReactions(ctx, threadID, m.ID); err == nil {
		preview.Reactions = messages.SummarizeReactions(rows, userID)
	}
	return preview
}

// previewRunes is how much of a post's first message a listing carries.
const previewRunes = 400

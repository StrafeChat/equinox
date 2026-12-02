package rooms

import (
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gocql/gocql"

	"github.com/StrafeChat/equinox/internal/id"
)

// Forum rooms (Discord's forum channels) and link rooms (Fluxer's link channels).
//
// A forum's settings and a post's own data are small documents that only ever change as a
// whole, so each is one JSON text column (rooms.forum, rooms.post) rather than a column per
// field: ForumSettings and PostInfo marshal themselves for gocql, and a nil pointer is a null.

const (
	// MaxForumTags is how many tags a forum may offer; MaxPostTags how many one post applies.
	MaxForumTags = 20
	MaxPostTags  = 5
	// MaxTagNameRunes bounds a tag's name.
	MaxTagNameRunes = 50
	// MaxEmojiNameBytes bounds a Unicode emoji (a few code points with joiners and modifiers).
	MaxEmojiNameBytes = 64
	// MaxLinkURLLength bounds a link room's URL.
	MaxLinkURLLength = 2048

	// ForumSortLatestActivity and ForumSortCreation are the default orders of a forum's posts.
	ForumSortLatestActivity = 0
	ForumSortCreation       = 1
	// ForumLayoutList and ForumLayoutGallery are the default ways a forum's posts are shown.
	ForumLayoutList    = 1
	ForumLayoutGallery = 2
)

var (
	ErrInvalidLinkURL     = errors.New("a link room needs an http or https URL of at most 2048 characters, without a username or password")
	ErrTooManyForumTags   = errors.New("a forum can offer at most 20 tags")
	ErrInvalidForumTag    = errors.New("a tag needs a name of 1-50 characters, unique in its forum, and at most one emoji")
	ErrInvalidForumOption = errors.New("invalid forum setting")
	ErrInvalidEmoji       = errors.New("an emoji is either a Unicode emoji or one of the space's custom emoji")
)

// ForumEmoji is a Unicode emoji (Name) or one of the space's custom emoji (ID).
type ForumEmoji struct {
	ID   int64  `json:"id,string,omitempty"`
	Name string `json:"name,omitempty"`
}

// ForumTag is one of the tags a forum offers its posts.
type ForumTag struct {
	ID    int64       `json:"id,string"`
	Name  string      `json:"name"`
	Emoji *ForumEmoji `json:"emoji,omitempty"`
	// Moderated tags can only be applied or removed by people with Manage Threads.
	Moderated bool `json:"moderated,omitempty"`
}

// ForumSettings is a forum room's configuration. Its guidelines are the room's topic.
type ForumSettings struct {
	Tags []ForumTag `json:"tags"`
	// RequireTag: a post needs at least one tag.
	RequireTag bool `json:"require_tag,omitempty"`
	// DefaultReaction is the reaction clients offer on every post.
	DefaultReaction *ForumEmoji `json:"default_reaction,omitempty"`
	SortOrder       int         `json:"sort_order"`
	Layout          int         `json:"layout"`
}

// PostInfo is a forum post's own data (on its thread room).
type PostInfo struct {
	Tags TagIDs `json:"tags,omitempty"`
	// Pinned: the post stays at the top of its forum (one per forum).
	Pinned bool `json:"pinned,omitempty"`
}

// TagIDs are a post's tag ids, written as decimal strings like every other snowflake (a
// JSON number past 2^53 loses digits in JavaScript). Reading accepts numbers too.
type TagIDs []int64

func (t TagIDs) MarshalJSON() ([]byte, error) {
	out := make([]string, len(t))
	for i, v := range t {
		out[i] = strconv.FormatInt(v, 10)
	}
	return json.Marshal(out)
}

func (t *TagIDs) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(TagIDs, 0, len(raw))
	for _, r := range raw {
		var v int64
		if len(r) > 0 && r[0] == '"' {
			var s string
			if err := json.Unmarshal(r, &s); err != nil {
				return err
			}
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return err
			}
			v = n
		} else if err := json.Unmarshal(r, &v); err != nil {
			return err
		}
		out = append(out, v)
	}
	*t = out
	return nil
}

// DefaultForumSettings is a new forum's configuration.
func DefaultForumSettings() *ForumSettings {
	return &ForumSettings{Tags: []ForumTag{}, SortOrder: ForumSortLatestActivity, Layout: ForumLayoutList}
}

// Tag returns the forum's tag with that id.
func (f *ForumSettings) Tag(tagID int64) (ForumTag, bool) {
	if f != nil {
		for _, t := range f.Tags {
			if t.ID == tagID {
				return t, true
			}
		}
	}
	return ForumTag{}, false
}

// HasTag reports whether a post applies a tag.
func (p *PostInfo) HasTag(tagID int64) bool {
	if p != nil {
		for _, t := range p.Tags {
			if t == tagID {
				return true
			}
		}
	}
	return false
}

// ---- validation -------------------------------------------------------------------------

// NormalizeLinkURL checks and tidies a link room's URL: absolute http or https, a host, no
// credentials, at most MaxLinkURLLength characters.
func NormalizeLinkURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxLinkURLLength || strings.ContainsAny(raw, " \t\r\n") {
		return "", ErrInvalidLinkURL
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Opaque != "" {
		return "", ErrInvalidLinkURL
	}
	return u.String(), nil
}

// validEmoji checks one emoji: exactly one of a custom emoji id (isCustom says whether the
// space has it) and a short Unicode string.
func validEmoji(e *ForumEmoji, isCustom func(int64) bool) error {
	if e == nil {
		return nil
	}
	e.Name = strings.TrimSpace(e.Name)
	switch {
	case e.ID != 0 && e.Name == "":
		if isCustom != nil && !isCustom(e.ID) {
			return ErrInvalidEmoji
		}
	case e.ID == 0 && e.Name != "":
		if len(e.Name) > MaxEmojiNameBytes || !utf8.ValidString(e.Name) || strings.ContainsAny(e.Name, " \t\r\n:<>") {
			return ErrInvalidEmoji
		}
	default:
		return ErrInvalidEmoji
	}
	return nil
}

// NormalizeForumSettings checks a forum's settings as a client sent them, keeping the ids of
// tags it already had and giving new tags (id 0, or an id the forum does not have) new ones.
// isCustom reports whether a custom emoji id belongs to the forum's space.
func NormalizeForumSettings(in *ForumSettings, existing *ForumSettings, isCustom func(int64) bool) (*ForumSettings, error) {
	if in == nil {
		return DefaultForumSettings(), nil
	}
	if len(in.Tags) > MaxForumTags {
		return nil, ErrTooManyForumTags
	}
	out := &ForumSettings{
		Tags:       make([]ForumTag, 0, len(in.Tags)),
		RequireTag: in.RequireTag,
		SortOrder:  in.SortOrder,
		Layout:     in.Layout,
	}
	if out.SortOrder != ForumSortLatestActivity && out.SortOrder != ForumSortCreation {
		return nil, ErrInvalidForumOption
	}
	if out.Layout == 0 {
		out.Layout = ForumLayoutList
	}
	if out.Layout != ForumLayoutList && out.Layout != ForumLayoutGallery {
		return nil, ErrInvalidForumOption
	}
	names := map[string]bool{}
	ids := map[int64]bool{}
	for _, t := range in.Tags {
		name := strings.TrimSpace(t.Name)
		if n := utf8.RuneCountInString(name); n == 0 || n > MaxTagNameRunes || names[name] {
			return nil, ErrInvalidForumTag
		}
		names[name] = true
		if t.Emoji != nil {
			e := *t.Emoji
			if err := validEmoji(&e, isCustom); err != nil {
				return nil, ErrInvalidForumTag
			}
			t.Emoji = &e
		}
		tagID := t.ID
		if _, ok := existing.Tag(tagID); !ok || ids[tagID] {
			tagID = id.Next()
		}
		ids[tagID] = true
		out.Tags = append(out.Tags, ForumTag{ID: tagID, Name: name, Emoji: t.Emoji, Moderated: t.Moderated})
	}
	if in.DefaultReaction != nil {
		e := *in.DefaultReaction
		if err := validEmoji(&e, isCustom); err != nil {
			return nil, err
		}
		out.DefaultReaction = &e
	}
	return out, nil
}

// ---- storage ----------------------------------------------------------------------------

// MarshalCQL stores the settings as JSON text (null when nil).
func (f *ForumSettings) MarshalCQL(info gocql.TypeInfo) ([]byte, error) {
	if f == nil {
		return nil, nil
	}
	return json.Marshal(f)
}

// UnmarshalCQL reads the JSON text back; a null or unreadable value leaves the defaults.
func (f *ForumSettings) UnmarshalCQL(info gocql.TypeInfo, data []byte) error {
	*f = ForumSettings{}
	if len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, f); err != nil {
		*f = *DefaultForumSettings()
	}
	if f.Tags == nil {
		f.Tags = []ForumTag{}
	}
	return nil
}

// MarshalCQL stores the post data as JSON text (null when nil).
func (p *PostInfo) MarshalCQL(info gocql.TypeInfo) ([]byte, error) {
	if p == nil {
		return nil, nil
	}
	return json.Marshal(p)
}

// UnmarshalCQL reads the JSON text back; a null or unreadable value is an untagged post.
func (p *PostInfo) UnmarshalCQL(info gocql.TypeInfo, data []byte) error {
	*p = PostInfo{}
	if len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, p); err != nil {
		*p = PostInfo{}
	}
	return nil
}

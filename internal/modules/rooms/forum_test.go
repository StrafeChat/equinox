package rooms

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gocql/gocql"
)

func TestNormalizeLinkURL(t *testing.T) {
	ok := map[string]string{
		"https://strafe.chat/docs":     "https://strafe.chat/docs",
		"  http://example.com/a?b=c  ": "http://example.com/a?b=c",
	}
	for in, want := range ok {
		if got, err := NormalizeLinkURL(in); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "example.com", "ftp://example.com", "javascript:alert(1)", "https://user:pw@example.com",
		"https://", "data:text/html,hi", "https://exa mple.com", "https://example.com/" + strings.Repeat("a", 2048),
	} {
		if _, err := NormalizeLinkURL(in); !errors.Is(err, ErrInvalidLinkURL) {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestNormalizeForumSettings(t *testing.T) {
	existing := &ForumSettings{Tags: []ForumTag{{ID: 7, Name: "Solved"}}}
	custom := func(id int64) bool { return id == 99 }
	out, err := NormalizeForumSettings(&ForumSettings{
		Tags: []ForumTag{
			{ID: 7, Name: " Solved "},
			{ID: 12345, Name: "Bug", Emoji: &ForumEmoji{Name: "🐛"}, Moderated: true},
			{Name: "Idea", Emoji: &ForumEmoji{ID: 99}},
		},
		RequireTag:      true,
		DefaultReaction: &ForumEmoji{Name: "👍"},
		SortOrder:       ForumSortCreation,
	}, existing, custom)
	if err != nil {
		t.Fatal(err)
	}
	if out.Tags[0].ID != 7 || out.Tags[0].Name != "Solved" {
		t.Errorf("an existing tag kept its id: %+v", out.Tags[0])
	}
	if out.Tags[1].ID == 12345 || out.Tags[1].ID == 0 || out.Tags[2].ID == 0 {
		t.Errorf("new tags get new ids: %+v", out.Tags)
	}
	if out.Layout != ForumLayoutList || !out.RequireTag || out.DefaultReaction.Name != "👍" || !out.Tags[1].Moderated {
		t.Errorf("settings %+v", out)
	}

	bad := []*ForumSettings{
		{Tags: []ForumTag{{Name: ""}}},
		{Tags: []ForumTag{{Name: "a"}, {Name: "a"}}},
		{Tags: []ForumTag{{Name: strings.Repeat("x", 51)}}},
		{Tags: []ForumTag{{Name: "a", Emoji: &ForumEmoji{ID: 5}}}},
		{Tags: []ForumTag{{Name: "a", Emoji: &ForumEmoji{ID: 99, Name: "🐛"}}}},
		{SortOrder: 3},
		{Layout: 9},
		{DefaultReaction: &ForumEmoji{}},
		{DefaultReaction: &ForumEmoji{Name: "<script>"}},
	}
	for i, in := range bad {
		if _, err := NormalizeForumSettings(in, nil, custom); err == nil {
			t.Errorf("bad settings %d accepted: %+v", i, in)
		}
	}
	many := &ForumSettings{}
	for i := 0; i <= MaxForumTags; i++ {
		many.Tags = append(many.Tags, ForumTag{Name: strings.Repeat("t", i+1)})
	}
	if _, err := NormalizeForumSettings(many, nil, custom); !errors.Is(err, ErrTooManyForumTags) {
		t.Errorf("21 tags: %v", err)
	}
}

func TestForumColumnsRoundTrip(t *testing.T) {
	info := gocql.NewNativeType(4, gocql.TypeText, "")
	in := &ForumSettings{Tags: []ForumTag{{ID: 3, Name: "Q"}}, RequireTag: true, SortOrder: 1, Layout: 2}
	raw, err := gocql.Marshal(info, in)
	if err != nil {
		t.Fatal(err)
	}
	var out *ForumSettings
	if err := gocql.Unmarshal(info, raw, &out); err != nil {
		t.Fatal(err)
	}
	if out == nil || len(out.Tags) != 1 || out.Tags[0].ID != 3 || !out.RequireTag || out.Layout != 2 {
		t.Fatalf("round trip %+v", out)
	}
	// A nil pointer is a null, and a null reads back as nil.
	var none *ForumSettings
	if raw, err := gocql.Marshal(info, none); err != nil || raw != nil {
		t.Fatalf("nil marshals to %v %v", raw, err)
	}
	var back *PostInfo
	if err := gocql.Unmarshal(info, nil, &back); err != nil || back != nil {
		t.Fatalf("null unmarshals to %+v %v", back, err)
	}
	post := &PostInfo{Tags: []int64{3}, Pinned: true}
	raw, _ = gocql.Marshal(info, post)
	if err := gocql.Unmarshal(info, raw, &back); err != nil || back == nil || !back.Pinned || !back.HasTag(3) {
		t.Fatalf("post round trip %+v %v", back, err)
	}
}

func TestTagIDsTravelAsStrings(t *testing.T) {
	b, err := json.Marshal(PostInfo{Tags: TagIDs{2127990157360500736}})
	if err != nil || string(b) != `{"tags":["2127990157360500736"]}` {
		t.Fatalf("got %s, %v", b, err)
	}
	var p PostInfo
	if err := json.Unmarshal([]byte(`{"tags":["2127990157360500736",5]}`), &p); err != nil || len(p.Tags) != 2 || p.Tags[0] != 2127990157360500736 || p.Tags[1] != 5 {
		t.Fatalf("got %+v, %v", p, err)
	}
}

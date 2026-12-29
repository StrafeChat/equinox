package rooms

import (
	"testing"
	"time"
)

func TestRetentionFor(t *testing.T) {
	now := time.Now().UTC()
	long, recent := now.Add(-48*time.Hour), now.Add(-time.Hour)
	text := func(days int, at *time.Time) *Room {
		return &Room{Type: TypeSpaceText, RetentionDays: days, RetentionAt: at}
	}
	thread, forum := &Room{Type: TypeThread}, &Room{Type: TypeForum}
	space := Retention{Days: 30, Since: long}
	for name, tc := range map[string]struct {
		room, parent *Room
		space        Retention
		want         int // days that apply, 0 for never
		due          bool
	}{
		"nothing set":                {text(0, nil), nil, Retention{}, 0, false},
		"the space's":                {text(0, nil), nil, space, 30, true},
		"its own":                    {text(7, &long), nil, space, 7, true},
		"its own, without a space's": {text(7, &long), nil, Retention{}, 7, true},
		"keeps everything":           {text(RetentionKeep, &long), nil, space, 0, false},
		"changed an hour ago":        {text(7, &recent), nil, space, 7, false},
		"back to the space's":        {text(0, &recent), nil, space, 30, false},
		"the space's just changed":   {text(0, nil), nil, Retention{Days: 30, Since: recent}, 30, false},
		"a voice room's chat":        {&Room{Type: TypeSpaceVoice}, nil, space, 30, true},
		"a thread":                   {thread, text(7, &long), space, 7, true},
		"a thread in a kept room":    {thread, text(RetentionKeep, &long), space, 0, false},
		"a forum post":               {thread, forum, space, 0, false},
		"a thread without its room":  {thread, nil, space, 0, false},
		"a private message":          {&Room{Type: TypePM}, nil, space, 0, false},
	} {
		rule := RetentionFor(tc.room, tc.parent, tc.space)
		cutoff, due := rule.Cutoff(now)
		if rule.Days != tc.want || due != tc.due {
			t.Errorf("%s: %d days, due %v; want %d, %v", name, rule.Days, due, tc.want, tc.due)
		}
		if due && !cutoff.Equal(now.AddDate(0, 0, -tc.want)) {
			t.Errorf("%s: deletes before %s", name, cutoff)
		}
	}
	if ValidRetention(-1, false) || !ValidRetention(-1, true) || ValidRetention(-2, true) || ValidRetention(MaxRetentionDays+1, true) || !ValidRetention(0, false) {
		t.Error("the days that can be set are wrong")
	}
}

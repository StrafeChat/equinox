package spaces

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/nebula"
	"github.com/StrafeChat/equinox/internal/safego"
)

func reminderKind(minutes int) string { return strconv.Itoa(minutes) }

// reminderOf is which reminder a queue row is and the start it is about. It is false when the
// event has moved since, or when it is too late: an instance that was down says nothing about
// what is already over.
func reminderOf(e *SpaceEvent, d EventDue, now time.Time) (minutes int, start time.Time, ok bool) {
	minutes, err := strconv.Atoi(d.Kind)
	if err != nil {
		return 0, start, false
	}
	want := d.At.Add(time.Duration(minutes) * time.Minute)
	start, end := e.Occurrence(now)
	if e.Recurrence == RecurrenceWeekly && want.After(start) {
		// The previous occurrence may still be running when we remind.
		start, end = e.Occurrence(end)
	}
	return minutes, start, end.After(now) && start.Equal(want)
}

// reminderText is a message from the instance's official account, about names other people
// chose, so they may not look like anything but a name (plainName).
func reminderText(e *SpaceEvent, space, link string, in time.Duration) string {
	when := "is starting now"
	switch m := int(in.Round(time.Minute) / time.Minute); {
	case m <= -1:
		when = "has started"
	case m >= 120:
		when = fmt.Sprintf("starts in %d hours", (m+30)/60)
	case m >= 55:
		when = "starts in an hour"
	case m > 1:
		when = fmt.Sprintf("starts in %d minutes", m)
	case m == 1:
		when = "starts in a minute"
	}
	text := fmt.Sprintf("The reminder you asked for: the event “%s” in “%s” %s.", plainName(e.Title), plainName(space), when)
	if link != "" {
		text += "\n" + link
	}
	return text
}

// plainName keeps a name from becoming a link, a mention or markup.
func plainName(s string) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune("<>[]()`*_~|\\#@:/“”", r) || r < ' ' {
			return ' '
		}
		return r
	}, s)
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = strings.ReplaceAll(w, ".", "․") // a dot that no client takes for a web address
	}
	return strings.Join(words, " ")
}

func eventCoverPrefix(spaceID int64) string { return "spaces/events/" + id.Format(spaceID) + "/" }

// releaseEventCover deletes, best-effort and off the request, a picture nothing shows any
// more, if it is one this instance stored for this space.
func (s *Service) releaseEventCover(ctx context.Context, spaceID int64, url string) {
	if url == "" || s.cfg == nil || strings.TrimSpace(s.cfg.Nebula.BaseURL) == "" || strings.TrimSpace(s.cfg.Nebula.UploadSecret) == "" {
		return
	}
	neb := s.cfg.Nebula
	for _, base := range []string{neb.PublicURL, neb.BaseURL} {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		name, ok := strings.CutPrefix(url, base+"/v1/"+eventCoverPrefix(spaceID))
		if base == "" || !ok || !memberBlobNameRe.MatchString(name) {
			continue
		}
		bg := context.WithoutCancel(ctx)
		safego.Go("spaces", func() {
			memberBlobReleases <- struct{}{}
			defer func() { <-memberBlobReleases }()
			ctx, cancel := context.WithTimeout(bg, 10*time.Second)
			defer cancel()
			if err := nebula.Delete(ctx, neb.BaseURL, neb.UploadSecret, eventCoverPrefix(spaceID)+name); err != nil {
				logger.Err("spaces", err, map[string]any{"space_id": spaceID, "stage": "event cover"})
			}
		})
		return
	}
}

package spaces

import (
	"context"
	"errors"
	"testing"
	"time"
)

type birthdayUsers struct {
	*profileUsers
	failDay int
}

func (r *birthdayUsers) ListBirthdaysOn(_ context.Context, month, day int) ([]int64, error) {
	if day == r.failDay {
		r.failDay = 0
		return nil, errors.New("index unavailable")
	}
	var ids []int64
	for _, u := range r.users {
		if day == u.DateOfBirth.Day() && month == int(u.DateOfBirth.Month()) {
			ids = append(ids, u.ID)
		}
	}
	return ids, nil
}

func TestBirthdayPass(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		year, day, failDay, first, total int
	}{
		{"retry failed index", 2028, 28, 28, 0, 1},
		{"leap year", 2028, 29, 0, 1, 1},
		{"ordinary year", 2027, 28, 0, 2, 2},
		{"retry leap birthday only", 2027, 28, 29, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := privateWorld(t)
			room := int64(roomPublic)
			w.repo.spaces[rfSpace].BirthdayChannelID = &room
			w.svc.userRepo = &birthdayUsers{w.users, tc.failDay}
			for i, uid := range []int64{rfPlainID, rfMemberID, rfOwnerID} {
				u := w.users.users[uid]
				u.BirthdayOptIn = i != 2
				u.DateOfBirth = time.Date(2000, 2, 28+i%2, 0, 0, 0, 0, time.UTC)
				u.Spaces = []int64{rfSpace}
			}
			posted := 0
			w.svc.SetSystemMessenger(func(context.Context, int64, []int64, string, string) (int64, error) { posted++; return 1, nil })
			now := time.Date(tc.year, 2, tc.day, 0, 0, 0, 0, time.UTC)
			for hour, want := range []int{tc.first, tc.total, tc.total} {
				w.svc.runBirthdays(context.Background(), now.Add(time.Duration(hour)*time.Hour))
				if posted != want {
					t.Fatalf("after pass %d: %d greetings, want %d", hour+1, posted, want)
				}
			}
		})
	}
}

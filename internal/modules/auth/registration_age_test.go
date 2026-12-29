package auth

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func TestRegistrationBirthdateHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		status      int
	}{
		{"missing", "", 400},
		{"null", `,"date_of_birth":null`, 400},
		{"malformed", `,"date_of_birth":"2001-02-29T00:00:00Z"`, 400},
		{"too early", `,"date_of_birth":"1899-12-31T00:00:00Z"`, 400},
		{"future", `,"date_of_birth":"2999-01-01T00:00:00Z"`, 400},
		{"underage", `,"date_of_birth":"2023-04-01T00:00:00Z"`, 400},
		{"valid", `,"date_of_birth":"2000-02-29T00:00:00.000Z"`, 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, users := ssoTestService(t, "off")
			app := fiber.New()
			app.Post("/auth/register", NewHandler(s).Register)
			body := `{"email":"new@example.org","username":"newbie","password":"longenough"` + tc.field + "}"
			req := httptest.NewRequest("POST", "/auth/register", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			res, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.status || (len(users.rows) == 1) != (tc.status == 201) {
				t.Errorf("status %d, created %d users, want status %d", res.StatusCode, len(users.rows), tc.status)
			}
		})
	}
}

func TestValidRegistrationBirthdate(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if !ValidRegistrationBirthdate(time.Date(2013, 12, 2, 0, 0, 0, 0, time.UTC), now) {
		t.Error("13 today")
	}
	if ValidRegistrationBirthdate(time.Date(2013, 12, 3, 0, 0, 0, 0, time.UTC), now) {
		t.Error("13 tomorrow")
	}
	if ValidRegistrationBirthdate(time.Time{}, now) || ValidRegistrationBirthdate(now.AddDate(0, 0, 1), now) {
		t.Error("zero or future")
	}
	leapDay := time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC)
	if ValidRegistrationBirthdate(time.Date(2015, 3, 1, 0, 0, 0, 0, time.UTC), leapDay) {
		t.Error("March 1 birthday admitted a day early")
	}
	if ValidRegistrationBirthdate(time.Date(2013, 12, 3, 0, 0, 0, 0, time.FixedZone("east", 14*3600)), now) {
		t.Error("a UTC offset moved the birthday a day earlier")
	}
}

func TestUnderage(t *testing.T) {
	now := time.Now().UTC()
	born := func(years, days int) time.Time { return now.AddDate(-years, 0, -days) }
	remote := int64(1)
	for name, tc := range map[string]struct {
		u    *User
		want bool
	}{
		"nobody":             {nil, false},
		"no date":            {&User{}, false},
		"15":                 {&User{DateOfBirth: born(15, 0)}, true},
		"18 in a week":       {&User{DateOfBirth: born(18, -7)}, true},
		"18 a week ago":      {&User{DateOfBirth: born(18, 7)}, false},
		"40":                 {&User{DateOfBirth: born(40, 0)}, false},
		"a bot":              {&User{DateOfBirth: born(1, 0), Bot: true}, false},
		"another instance's": {&User{DateOfBirth: born(15, 0), HomeDomain: "b.example", RemoteID: &remote}, false},
	} {
		if got := tc.u.Underage(); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

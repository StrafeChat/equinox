package auth

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	z "github.com/Oudwins/zog"
	"github.com/Oudwins/zog/parsers/zjson"
)

var loginSchema = z.Struct(z.Shape{
	"Email":         z.String().Trim().Email(z.Message("email must be valid")).Required(z.Message("email is required")),
	"Password":      z.String().Required(z.Message("password is required")),
	"SSOLinkTicket": z.String().Trim().Max(128).Optional(),
})

var registerSchema = z.Struct(z.Shape{
	"Email":       z.String().Trim().Email(z.Message("email must be valid")).Required(z.Message("email is required")),
	"Username":    z.String().Trim().Min(2, z.Message("username must be at least 2 characters")).Max(32, z.Message("username must be at most 32 characters")).Required(z.Message("username is required")),
	"Password":    z.String().Min(8, z.Message("password must be at least 8 characters")).Required(z.Message("password is required")),
	"DateOfBirth": z.Time().Required(z.Message("date of birth is required")),
	// Optional here: whether a token is actually required depends on instance config, so
	// the handler decides and can return a captcha-specific error rather than "validation failed".
	"CaptchaToken": z.String().Optional(),
	// Same reasoning as CaptchaToken: whether it is required depends on instance config.
	"Invite": z.String().Trim().Max(64, z.Message("invite code is too long")).Optional(),
})

// ValidRegistrationBirthdate checks the supplied calendar date against today's
// UTC date. Compare anniversaries so a February 29 cutoff never rolls over
// and admits someone born on March 1 a day early.
func ValidRegistrationBirthdate(dob, now time.Time) bool {
	return dob.Year() >= 1900 && reachedAge(dob, 13, now)
}

func reachedAge(dob time.Time, years int, now time.Time) bool {
	y, m, d := dob.Date()
	return !time.Date(y+years, m, d, 0, 0, 0, 0, time.UTC).After(now)
}

func ParseLoginBody(body []byte, out *LoginInput) z.ZogIssueList {
	return loginSchema.Parse(zjson.Decode(bytes.NewReader(body)), out)
}

func ParseRegisterBody(body []byte, out *RegisterInput) z.ZogIssueList {
	return registerSchema.Parse(zjson.Decode(bytes.NewReader(body)), out)
}

func formatValidationErrors(errs z.ZogIssueList) string {
	if len(errs) == 0 {
		return "validation failed"
	}
	parts := make([]string, 0, len(errs))
	for _, e := range errs {
		msg := strings.TrimSpace(e.Message)
		if msg == "" {
			field := fieldNameFromPath(e.Path)
			msg = fmt.Sprintf("%s: validation failed", field)
		}
		parts = append(parts, msg)
	}
	return strings.Join(parts, "; ")
}

func fieldNameFromPath(path []string) string {
	if len(path) == 0 {
		return "field"
	}
	// Convert PascalCase (e.g. "Username") to user-friendly (e.g. "username")
	s := path[len(path)-1]
	if s == "" {
		return "field"
	}
	return strings.ToLower(s[:1]) + s[1:]
}

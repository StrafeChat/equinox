package auth

import (
	"context"
	"runtime"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// bcryptSem caps concurrent password-hashing operations to GOMAXPROCS so a distributed
// login/register burst cannot starve every CPU core and stall unrelated API requests.
var bcryptSem = make(chan struct{}, max(2, runtime.GOMAXPROCS(0)))

func bcryptCompare(ctx context.Context, hashedPassword, password []byte) error {
	select {
	case bcryptSem <- struct{}{}:
		defer func() { <-bcryptSem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return bcrypt.CompareHashAndPassword(hashedPassword, password)
}

func bcryptGenerate(ctx context.Context, password []byte, cost int) ([]byte, error) {
	select {
	case bcryptSem <- struct{}{}:
		defer func() { <-bcryptSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return bcrypt.GenerateFromPassword(password, cost)
}

// VerifyUserPassword re-checks an account's password for a step-up outside this module -
// the key-backup version endpoints call it through a hook, since a wrong "new backup" there
// is what lets a hijacked session harvest a user's room keys. It is the same check
// DisableTOTP and the other security-sensitive settings make, exported so a caller does not
// have to construct the whole auth Service to get it.
//
// Fails with ErrInvalidCredentials on a mismatch, an unknown user, or an account with no
// password of its own (remote shadows, bots).
func VerifyUserPassword(ctx context.Context, repo UserRepository, userID int64, password string) error {
	u, err := repo.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	if u == nil {
		return ErrInvalidCredentials
	}
	return verifyPasswordFor(ctx, repo, u, password)
}

// verifyPasswordFor is the one place a re-auth compares a password. It deliberately
// re-fetches by email rather than trusting the *User in hand: GetByID may be cache-served,
// and the cache never carries PasswordHash (see cached_user_repo.go), so a cached user's
// hash reads as empty and would make every re-auth fail. GetByEmail is never cached, so it
// always sees the real column.
func verifyPasswordFor(ctx context.Context, repo UserRepository, u *User, password string) error {
	_, err := passwordMatches(ctx, repo, u, password)
	return err
}

// passwordMatches is verifyPasswordFor that also hands back the uncached row it checked
// against, for a caller that goes on to decide things about the account (the email-change
// step-up). ErrInvalidCredentials on any mismatch.
func passwordMatches(ctx context.Context, repo UserRepository, u *User, password string) (*User, error) {
	real, err := repo.GetByEmail(ctx, strings.ToLower(u.Email))
	if err != nil {
		return nil, err
	}
	if real == nil || real.ID != u.ID {
		return nil, ErrInvalidCredentials
	}
	// A step-up token from an SSO re-authentication stands in for the password (an SSO
	// account may not have one). Anything else, a token that is not live included, is
	// compared as a password.
	if ok, err := checkSSOStepUp(ctx, real.ID, password); err != nil {
		return nil, err
	} else if ok {
		return real, nil
	}
	if real.PasswordHash == "" {
		return nil, ErrInvalidCredentials
	}
	if bcryptCompare(ctx, []byte(real.PasswordHash), []byte(password)) != nil {
		return nil, ErrInvalidCredentials
	}
	return real, nil
}

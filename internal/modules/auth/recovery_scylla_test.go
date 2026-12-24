package auth

import (
	"context"
	"errors"
	"testing"
)

func TestRecoveryLifecycleScylla(t *testing.T) {
	users, db := scyllaChangeEmailRepo(t)
	if err := db.Query("CREATE TABLE recovery_codes_by_user (user_id bigint, code_hash text, used_at timestamp, created_at timestamp, PRIMARY KEY(user_id,code_hash))").Exec(); err != nil {
		t.Fatal(err)
	}
	tf := NewTwoFactorRepository(users.session)
	ctx := context.Background()
	if err := tf.CreateRecoveryCodes(ctx, 101, []string{"old", "spent"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "spent"); err != nil || !ok {
		t.Fatalf("first use: %t, %v", ok, err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "spent"); err != nil || ok {
		t.Fatalf("second use: %t, %v", ok, err)
	}
	if err := tf.CreateRecoveryCodes(ctx, 101, []string{"fresh"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "old"); err != nil || ok {
		t.Errorf("retired code accepted: %t, %v", ok, err)
	}
	if n, err := tf.CountUnusedRecoveryCodes(ctx, 101); err != nil || n != 1 {
		t.Errorf("replacement count %d: %v", n, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := tf.CreateRecoveryCodes(cancelled, 101, []string{"cancelled"}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled replacement: %v", err)
	}
	if ok, err := tf.ConsumeRecoveryCode(ctx, 101, "fresh"); err != nil || !ok {
		t.Errorf("previous set lost: %t, %v", ok, err)
	}
}

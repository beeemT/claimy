//go:build integration && fixtures

package mysql

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/beeemT/claimy/internal/claims"
)

func (q *queueScenario) testDeadlines(t *testing.T) {
	// Grant at 23:59 Berlin time, then ACK at 00:01 on the spring DST transition day.
	grantAt := time.Date(2026, 3, 28, 22, 59, 0, 0, time.UTC)
	setOperationTime(q.repo, grantAt)
	defer setOperationTime(q.repo, q.now)

	holder := q.acquired(t, q.holder, queueRequest("deadlines", "holder", "", claims.Sandbox))
	short := queueRequest("deadlines", "short", "api", claims.Sandbox)
	short.ExpiresAt = fixedPointer(grantAt.Add(2 * time.Minute))
	capped := q.queued(t, q.first, short)
	standard := q.queued(t, q.second, queueRequest("deadlines", "default", "worker", claims.Sandbox))
	mustRelease(q.ctx, t, q.repo, q.holder, holder.ID, "deadlines-release", "deadlines-release")
	q.stored(t, capped, "granted")
	q.stored(t, standard, "granted")

	probe := queueRequest("deadlines", "probe", "api", claims.Sandbox)
	probe.WaitTimeout = 0
	busy, err := q.service.Acquire(q.ctx, q.holder, probe)
	if err != nil || len(busy.Conflicts) != 1 || !busy.Conflicts[0].ExpiresAt.Equal(*short.ExpiresAt) {
		t.Fatalf("expected provisional grant capped at %s, got %+v, %v", short.ExpiresAt, busy, err)
	}

	setOperationTime(q.repo, *short.ExpiresAt)
	q.ticket(t, q.first, capped, "ack", "expired")
	claim := q.ticket(t, q.second, standard, "ack", "acquired")
	want := time.Date(2026, 3, 30, 10, 0, 0, 0, time.UTC)
	if !claim.ExpiresAt.Equal(want) {
		t.Fatalf("expected Berlin noon the day after ACK (%s), got %s", want, claim.ExpiresAt)
	}
}

func (q *queueScenario) testSkipLocked(t *testing.T) {
	setOperationTime(q.repo, q.now.Add(-2*time.Minute))
	defer setOperationTime(q.repo, q.now)
	waiter := func(group string, expiry time.Time) string {
		t.Helper()
		holder := queueRequest(group, "holder", "", claims.Sandbox)
		holder.ExpiresAt = &expiry
		q.acquired(t, q.holder, holder)

		return q.queued(t, q.first, queueRequest(group, "wait", "", claims.Sandbox))
	}
	locked := waiter("locked", q.now.Add(-time.Minute))
	independent := waiter("independent", q.now)
	setOperationTime(q.repo, q.now)

	tx, err := q.db.BeginTx(q.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Error(err)
		}
	}()
	var id uint64
	if err = tx.QueryRowContext(q.ctx, `SELECT id FROM app_groups WHERE canonical_name = 'locked' FOR UPDATE`).Scan(&id); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(q.ctx, 5*time.Second)
	defer cancel()
	if err = q.repo.PromoteDue(ctx); err != nil {
		t.Fatal(err)
	}
	q.stored(t, locked, "queued")
	q.stored(t, independent, "granted")

	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = q.repo.PromoteDue(q.ctx); err != nil {
		t.Fatal(err)
	}
	q.stored(t, locked, "granted")
}

//go:build integration && fixtures

package mysql

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/beeemT/claimy/internal/claims"
	"github.com/gosoline-project/sqlc"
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

func (q *queueScenario) testLockedExpiry(t *testing.T) {
	setOperationTime(q.repo, q.now.Add(-time.Hour))
	defer setOperationTime(q.repo, q.now)
	q.acquired(t, q.holder, queueRequest("late", "holder", "", claims.Sandbox))
	req := queueRequest("late", "expired", "", claims.Sandbox)
	req.WaitTimeout = time.Minute
	id := q.queued(t, q.first, req)
	setOperationTime(q.repo, q.now)

	barrier := q.lockGroup(t, "late")
	ctx, cancel := context.WithTimeout(q.ctx, 5*time.Second)
	defer cancel()
	_, err := q.service.Ticket(ctx, q.first, claims.TicketRequest{TicketID: id, Action: "get", Wait: 20 * time.Second})
	if unlockErr := barrier.Rollback(); unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if ctx.Err() != nil {
		t.Fatal("poll occupied a connection until the caller timed out")
	}
	mustErrorCode(t, err, claims.StorageError)
	q.stored(t, id, "queued")
	q.ticket(t, q.first, id, "get", "expired")
}

func (q *queueScenario) testIndependentRelease(t *testing.T) {
	active := q.acquired(t, q.holder, queueRequest("handoff", "owner", "", claims.Sandbox))
	other := q.acquired(t, q.holder, queueRequest("unrelated", "owner", "", claims.Sandbox))
	first := q.queued(t, q.first, queueRequest("handoff", "one", "one", claims.Sandbox))
	unrelated := q.queued(t, q.first, queueRequest("unrelated", "other", "", claims.Sandbox))
	second := q.queued(t, q.second, queueRequest("handoff", "two", "two", claims.Sandbox))

	// Hold an actual promotion scan open while releasing in the adjacent
	// group. Its grant must be able to insert into the queue order index.
	ctx, cancel := context.WithTimeout(q.ctx, 2*time.Second)
	defer cancel()
	err := q.repo.withWriteTransaction(q.ctx, func(tx *sql.Tx) error {
		var groupID uint64
		if err := tx.QueryRowContext(q.ctx, `SELECT id FROM app_groups WHERE canonical_name = 'unrelated' FOR UPDATE`).Scan(&groupID); err != nil {
			return err
		}
		if err := promoteEligible(q.ctx, tx, groupID, q.now, &ticketChanges{}); err != nil {
			return err
		}
		var id string
		if err := tx.QueryRowContext(q.ctx, `SELECT id FROM claims WHERE id = ? FOR UPDATE`, other.ID).Scan(&id); err != nil {
			return err
		}
		_, err := q.service.Acquire(ctx, q.first, queueRequest("handoff", "three", "three", claims.Sandbox))
		if err != nil {
			return err
		}
		_, err = q.service.Release(ctx, q.holder, claims.ReleaseRequest{ClaimID: active.ID, RequestID: "independent-release"})

		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	q.stored(t, first, "granted")
	q.stored(t, second, "granted")
	q.stored(t, unrelated, "queued")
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

	tx := q.lockGroup(t, "locked")
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Error(err)
		}
	}()

	ctx, cancel := context.WithTimeout(q.ctx, 5*time.Second)
	defer cancel()
	if err := q.repo.PromoteDue(ctx); err != nil {
		t.Fatal(err)
	}
	q.stored(t, locked, "queued")
	q.stored(t, independent, "granted")

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := q.repo.PromoteDue(q.ctx); err != nil {
		t.Fatal(err)
	}
	q.stored(t, locked, "granted")
}

// Observe real snapshots: a subscription alone cannot prove the first read
// didn't already see the grant.
type observedTicketReads struct {
	sqlc.Client
	queued chan struct{}
}

func (c observedTicketReads) Get(ctx context.Context, dest any, query string, args ...any) error {
	err := c.Client.Get(ctx, dest, query, args...)
	if row, ok := dest.(*ticketSnapshot); err == nil && ok && row.Status == queued {
		c.queued <- struct{}{}
	}

	return err
}

func (q *queueScenario) testRemoteGrant(t *testing.T, client sqlc.Client) {
	holder := q.acquired(t, q.holder, queueRequest("remote", "owner", "", claims.Prod))
	id := q.queued(t, q.first, queueRequest("remote", "first", "", claims.Prod))
	reads := observedTicketReads{Client: client, queued: make(chan struct{}, 2)}
	reader := claims.NewService(New(reads))
	ctx, cancel := context.WithTimeout(q.ctx, 1500*time.Millisecond)
	defer cancel()
	poll := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			ticket, err := reader.Ticket(ctx, q.first, claims.TicketRequest{TicketID: id, Action: "get", Wait: 20 * time.Second})
			if err == nil && (ticket.Status != granted || ticket.TicketID != id || ticket.Claim != nil) {
				err = errors.New("poll did not return the provisional grant")
			}
			done <- err
		}()

		return done
	}
	disconnected, disconnect := context.WithCancel(ctx)
	defer disconnect()
	a, b := poll(disconnected), poll(ctx)
	for range 2 {
		select {
		case <-ctx.Done():
			t.Fatal("both polls did not read the queued ticket")
		case <-reads.queued:
		}
	}
	disconnect()
	if err := <-a; !errors.Is(err, context.Canceled) {
		t.Fatalf("disconnected poll: %v", err)
	}
	mustRelease(q.ctx, t, q.repo, q.holder, holder.ID, "remote-release", "remote-release")
	if err := <-b; err != nil {
		t.Fatalf("surviving poll missed remote grant: %v", err)
	}
	q.ticket(t, q.first, id, "ack", "acquired")
}

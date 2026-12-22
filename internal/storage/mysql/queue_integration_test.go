//go:build integration && fixtures

package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/beeemT/claimy/internal/claims"
)

func TestQueueScenarios(t *testing.T) {
	fixture, repo, now := newTestRepository(t)
	ctx, cancel := testContext(t)
	defer cancel()
	q := queueScenario{
		ctx: ctx, repo: repo, db: fixture.SQLDB, service: claims.NewService(repo), now: now,
		holder: testActor("holder@example.test", "holder", claims.REST, "", ""),
		first:  ciActor("first@example.test", "first", "job-one"),
		second: testActor("second@example.test", "second", claims.REST, "", ""),
	}
	t.Run("a blocked group does not reserve free apps", func(t *testing.T) {
		api := q.acquired(t, q.holder, queueRequest("agents", "api", "api", claims.Sandbox))
		group := q.queued(t, q.first, queueRequest("agents", "group", "", claims.Sandbox))
		free := queueRequest("agents", "worker", "worker", claims.Sandbox)
		free.WaitTimeout = 0
		worker := q.acquired(t, q.second, free)
		mustRelease(ctx, t, repo, q.holder, api.ID, "agents-free-api", "agents-free-api")
		q.stored(t, group, "queued")
		mustRelease(ctx, t, repo, q.second, worker.ID, "agents-free-worker", "agents-free-worker")
		q.stored(t, group, "granted")
	})
	t.Run("release grants every eligible waiter in order", q.testUtilization)
	t.Run("principal isolation and replay across ACK", q.testReplay)
	t.Run("concurrent ACK and cancel agree", func(t *testing.T) {
		other := New(fixture.NewClient(t))
		setOperationTime(other, now)
		q.testRace(t, claims.NewService(other))
	})
	t.Run("a newcomer cannot skip a second batch of grants", q.testBatch)
	t.Run("worker drains multiple batches on expiry in one pass", q.testWorkerBatches)
	t.Run("grant and ACK deadlines", q.testDeadlines)
	t.Run("a busy group does not stall other promotions", q.testSkipLocked)
	t.Run("release does not lock interleaved tickets from another group", q.testIndependentRelease)
	t.Run("parallel app agents bypass a blocked group on expiry", q.testParallel)
	t.Run("a second replica wakes duplicate polls after one disconnects", func(t *testing.T) {
		q.testRemoteGrant(t, fixture.NewClient(t))
	})
	t.Run("a locked group cannot strand an expired poll", q.testLockedExpiry)
	t.Run("worker expires waiters and unacknowledged grants", q.testExpiry)
}

func (q *queueScenario) testParallel(t *testing.T) {
	const n = 8
	before := q.now.Add(-time.Minute)
	setOperationTime(q.repo, before)
	holder := queueRequest("parallel", "block", "", claims.Sandbox)
	holder.ExpiresAt = &q.now
	q.acquired(t, q.holder, holder)
	q.acquired(t, q.holder, queueRequest("parallel", "prod", "", claims.Prod))
	group := q.queued(t, q.first, queueRequest("parallel", "both", "", claims.Sandbox, claims.Prod))
	barrier := q.lockGroup(t, "parallel")
	type attempt struct {
		result claims.AcquireResult
		err    error
	}
	done := make(chan attempt, n)
	for i := range n {
		go func() {
			name := fmt.Sprintf("agent-%d", i)
			actor := testActor(name+"@example.test", name, claims.REST, "", "")
			result, err := q.service.Acquire(q.ctx, actor, queueRequest("parallel", name, name, claims.Sandbox))
			done <- attempt{result, err}
		}()
	}
	err := waitForGroupContenders(q.ctx, barrier, "%INSERT INTO app_groups%", n)
	if unlockErr := barrier.Rollback(); unlockErr != nil {
		t.Error(unlockErr)
	}
	var ids []string
	for range n {
		got := <-done
		if got.err != nil || got.result.Ticket == nil {
			t.Errorf("enqueue: %+v, %v", got.result, got.err)

			continue
		}
		ids = append(ids, got.result.Ticket.TicketID)
	}
	if err != nil {
		t.Fatal(err)
	}
	setOperationTime(q.repo, q.now)
	// A new acquire hits the expiry boundary before the background worker.
	newcomer := queueRequest("parallel", "new", "agent-0", claims.Sandbox)
	newcomer.WaitTimeout = 0
	got, err := q.service.Acquire(q.ctx, q.second, newcomer)
	if err != nil || got.Acquired || len(got.Conflicts) != 1 || got.Conflicts[0].OwnerEmail != "agent-0@example.test" {
		t.Fatalf("newcomer beat existing agent: %+v, %v", got, err)
	}
	q.stored(t, group, "queued")
	for _, id := range ids {
		q.stored(t, id, "granted")
	}
}

func (q *queueScenario) testBatch(t *testing.T) {
	holder := q.acquired(t, q.holder, queueRequest("batch", "holder", "", claims.Sandbox))
	var last string
	for i := range 2*grantBatch + 1 {
		name := fmt.Sprintf("app-%d", i)
		last = q.queued(t, q.first, queueRequest("batch", name, name, claims.Sandbox))
	}
	mustRelease(q.ctx, t, q.repo, q.holder, holder.ID, "batch-release", "batch-release")
	if got := countRows(t, q.db, `SELECT COUNT(*) FROM claim_queue q JOIN app_groups g ON g.id = q.group_id
		WHERE g.canonical_name = 'batch' AND q.status = 'granted'`); got != grantBatch {
		t.Fatalf("release granted %d tickets, want %d", got, grantBatch)
	}
	q.stored(t, last, "queued")
	request := queueRequest("batch", "new", fmt.Sprintf("app-%d", 2*grantBatch), claims.Sandbox)
	request.WaitTimeout = 0
	got, err := q.service.Acquire(q.ctx, q.second, request)
	if err != nil || got.Acquired || len(got.Conflicts) != 1 || got.Conflicts[0].OwnerEmail != q.first.Email {
		t.Fatalf("newcomer beat the last eligible waiter: %+v, %v", got, err)
	}
	q.stored(t, last, "granted")
}

func (q *queueScenario) testWorkerBatches(t *testing.T) {
	const n = 2*grantBatch + 1
	setOperationTime(q.repo, q.now.Add(-time.Minute))
	holder := queueRequest("worker-batches", "holder", "", claims.Sandbox)
	holder.ExpiresAt = &q.now
	q.acquired(t, q.holder, holder)
	for i := range n {
		name := fmt.Sprintf("app-%d", i)
		q.queued(t, q.first, queueRequest("worker-batches", name, name, claims.Sandbox))
	}

	setOperationTime(q.repo, q.now)
	if err := q.repo.PromoteDue(q.ctx); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, q.db, `SELECT COUNT(DISTINCT q.claim_id) FROM claim_queue q JOIN app_groups g ON g.id = q.group_id
		WHERE g.canonical_name = 'worker-batches' AND q.status = 'granted'`); got != n {
		t.Fatalf("one worker pass granted %d distinct claims, want %d", got, n)
	}
}

type queueScenario struct {
	ctx                   context.Context
	repo                  *Repository
	db                    *sql.DB
	service               *claims.Service
	now                   time.Time
	holder, first, second claims.Actor
}

func queueRequest(group, id, app string, environments ...claims.Environment) claims.AcquireRequest {
	return claims.AcquireRequest{
		Scope: claims.Scope{Group: group, App: app}, Environments: environments,
		RequestID: group + "-" + id, WaitTimeout: time.Hour,
	}
}

func (q *queueScenario) acquired(t *testing.T, actor claims.Actor, request claims.AcquireRequest) *claims.Claim {
	t.Helper()
	result, err := q.service.Acquire(q.ctx, actor, request)
	if err != nil || !result.Acquired || result.Claim == nil || result.Ticket != nil {
		t.Fatalf("expected acquired for %s, got %+v, %v", request.RequestID, result, err)
	}

	return result.Claim
}

func (q *queueScenario) queued(t *testing.T, actor claims.Actor, request claims.AcquireRequest) string {
	t.Helper()
	result, err := q.service.Acquire(q.ctx, actor, request)
	if err != nil || result.Acquired || result.Claim != nil || result.Ticket == nil || result.Ticket.TicketID == "" || result.Ticket.Status != "queued" || result.Ticket.Claim != nil {
		t.Fatalf("expected queued for %s, got %+v, %v", request.RequestID, result, err)
	}

	return result.Ticket.TicketID
}

func (q *queueScenario) ticket(t *testing.T, actor claims.Actor, id, action, want string) *claims.Claim {
	t.Helper()
	got, err := q.service.Ticket(q.ctx, actor, claims.TicketRequest{TicketID: id, Action: action})
	if err != nil || got.TicketID != id || got.Status != want || (got.Claim != nil) != (want == "acquired") {
		t.Fatalf("%s %s: want %s, got %+v, %v", action, id, want, got, err)
	}

	return got.Claim
}

// Check the committed transition before polling can trigger another promotion.
func (q *queueScenario) stored(t *testing.T, id, want string) {
	t.Helper()
	var status string
	err := q.db.QueryRowContext(q.ctx, `SELECT status FROM claim_queue WHERE ticket_id = ?`, id).Scan(&status)
	if err != nil || status != want {
		t.Fatalf("ticket %s: want stored %s, got %s, %v", id, want, status, err)
	}
}

func (q *queueScenario) testUtilization(t *testing.T) {
	sandbox := q.acquired(t, q.holder, queueRequest("util", "sandbox", "", claims.Sandbox))
	prod := q.acquired(t, q.holder, queueRequest("util", "prod", "api", claims.Prod))
	both := queueRequest("util", "both", "", claims.Sandbox, claims.Prod)
	oldest := q.queued(t, q.second, both)
	api := q.queued(t, q.first, queueRequest("util", "api", "api", claims.Sandbox))
	competitor := q.queued(t, q.second, queueRequest("util", "competitor", "api", claims.Sandbox))
	sibling := q.queued(t, q.second, queueRequest("util", "worker", "worker", claims.Sandbox))
	otherJob := ciActor(q.first.Email, q.first.Subject, "job-two")
	overlap := q.queued(t, otherJob, queueRequest("util", "overlap", "api", claims.Sandbox))

	mustRelease(q.ctx, t, q.repo, q.holder, sandbox.ID, "free-sandbox", "free-sandbox")
	q.stored(t, oldest, "queued")
	q.stored(t, api, "granted")
	q.stored(t, competitor, "queued")
	q.stored(t, sibling, "granted")
	q.stored(t, overlap, "granted")
	claim := q.ticket(t, q.first, api, "ack", "acquired")
	mustRelease(q.ctx, t, q.repo, q.holder, prod.ID, "free-prod", "free-prod")
	mustRelease(q.ctx, t, q.repo, q.first, claim.ID, "free-api", "free-api")
	q.stored(t, oldest, "queued")
	q.ticket(t, q.second, competitor, "cancel", "cancelled")
	q.ticket(t, otherJob, overlap, "cancel", "cancelled")
	q.stored(t, oldest, "granted")
	q.ticket(t, otherJob, overlap, "ack", "cancelled")
	q.ticket(t, otherJob, overlap, "cancel", "cancelled")
	grant := q.ticket(t, q.second, oldest, "ack", "acquired")
	if grant.Scope != both.Scope || !slices.Equal(grant.Environments, both.Environments) {
		t.Fatalf("group grant did not cover both environments: %+v", grant)
	}
}

func (q *queueScenario) testReplay(t *testing.T) {
	holder := q.acquired(t, q.holder, queueRequest("replay", "holder", "", claims.Prod))
	request := queueRequest("replay", "wait", "api", claims.Prod)
	request.ExpiresAt = fixedPointer(q.now.Add(2 * time.Hour))
	id := q.queued(t, q.first, request)
	_, err := q.service.Ticket(q.ctx, q.first, claims.TicketRequest{TicketID: id, Action: "ack"})
	mustErrorCode(t, err, claims.ConflictError)
	changed := request
	changed.WaitTimeout += time.Microsecond
	_, err = q.service.Acquire(q.ctx, q.first, changed)
	mustErrorCode(t, err, claims.ConflictError)

	mustRelease(q.ctx, t, q.repo, q.holder, holder.ID, "replay-release", "replay-release")
	otherJob := ciActor(q.first.Email, q.first.Subject, "different-job")
	for _, action := range []string{"get", "ack", "cancel"} {
		_, err = q.service.Ticket(q.ctx, otherJob, claims.TicketRequest{TicketID: id, Action: action})
		mustErrorCode(t, err, claims.NotFound)
	}
	q.ticket(t, q.first, id, "get", "granted")
	if replay := q.queued(t, q.first, request); replay != id {
		t.Fatalf("acquire replay changed ticket from %s to %s", id, replay)
	}
	immediate := queueRequest("replay", "immediate", "api", claims.Prod)
	immediate.WaitTimeout = 0
	busy, err := q.service.Acquire(q.ctx, q.second, immediate)
	if err != nil || busy.Acquired || busy.Ticket != nil || len(busy.Conflicts) != 1 || !busy.Conflicts[0].ExpiresAt.Equal(q.now.Add(5*time.Minute)) {
		t.Fatalf("unacknowledged grant did not block for five minutes: %+v, %v", busy, err)
	}
	before := uint32(1)
	_, err = q.service.ChangeExpiry(q.ctx, q.second, claims.ExpiryRequest{
		ClaimID: busy.Conflicts[0].ID, RequestID: "extend-grant", ExpectedRevision: &before, ExpiresAt: q.now.Add(time.Hour),
	})
	mustErrorCode(t, err, claims.ConflictError)
	claim := q.ticket(t, q.first, id, "ack", "acquired")
	if claim.ID != busy.Conflicts[0].ID || !claim.ExpiresAt.Equal(*request.ExpiresAt) || claim.OwnerEmail != q.first.Email || claim.Source != claims.CI || claim.GitLab == nil || *claim.GitLab != *q.first.GitLab {
		t.Fatalf("ACK lost the original claim or job: %+v", claim)
	}
	for _, action := range []string{"ack", "cancel", "get"} {
		replay := q.ticket(t, q.first, id, action, "acquired")
		if replay.ID != claim.ID || !replay.ActiveNow || replay.Revision != claim.Revision {
			t.Fatalf("%s changed the acknowledged claim: %+v", action, replay)
		}
	}
	mustRelease(q.ctx, t, q.repo, q.first, claim.ID, "replay-end", "replay-end")
	for _, replay := range []*claims.Claim{q.acquired(t, q.first, request), q.ticket(t, q.first, id, "ack", "acquired")} {
		if replay.ID != claim.ID || replay.ActiveNow {
			t.Fatalf("replay did not report the released claim: %+v", replay)
		}
	}
}

func (q *queueScenario) testRace(t *testing.T, other *claims.Service) {
	holder := q.acquired(t, q.holder, queueRequest("race", "holder", "", claims.Sandbox))
	id := q.queued(t, q.first, queueRequest("race", "first", "", claims.Sandbox))
	next := q.queued(t, q.second, queueRequest("race", "second", "", claims.Sandbox))
	mustRelease(q.ctx, t, q.repo, q.holder, holder.ID, "race-release", "race-release")

	barrier := q.lockGroup(t, "race")
	var ack, cancelled claims.QueueTicket
	var ackErr, cancelErr error
	var racers sync.WaitGroup
	racers.Go(func() {
		cancelled, cancelErr = other.Ticket(q.ctx, q.first, claims.TicketRequest{TicketID: id, Action: "cancel"})
	})
	racers.Go(func() {
		ack, ackErr = q.service.Ticket(q.ctx, q.first, claims.TicketRequest{TicketID: id, Action: "ack"})
	})
	err := waitForGroupContenders(q.ctx, barrier, "%app_groups%FOR UPDATE", 2)
	if unlockErr := barrier.Rollback(); unlockErr != nil {
		t.Error(unlockErr)
	}
	racers.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if ackErr != nil || cancelErr != nil || ack.Status != cancelled.Status {
		t.Fatalf("ACK and cancellation diverged: %+v (%v), %+v (%v)", ack, ackErr, cancelled, cancelErr)
	}
	switch ack.Status {
	case "acquired":
		if ack.Claim == nil || cancelled.Claim == nil || ack.Claim.ID != cancelled.Claim.ID || !cancelled.Claim.ActiveNow {
			t.Fatalf("cancel lost the acknowledged claim: %+v, %+v", ack, cancelled)
		}
		q.stored(t, next, "queued")
		mustRelease(q.ctx, t, q.repo, q.first, ack.Claim.ID, "race-end", "race-end")
	case "cancelled":
		if ack.Claim != nil || cancelled.Claim != nil {
			t.Fatalf("cancelled ticket exposed a claim: %+v, %+v", ack, cancelled)
		}
	default:
		t.Fatalf("unexpected race outcome: %+v", ack)
	}
	q.stored(t, next, "granted")
}

func (q *queueScenario) lockGroup(t *testing.T, name string) *sql.Tx {
	t.Helper()
	tx, err := q.db.BeginTx(q.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var id uint64
	if err = tx.QueryRowContext(q.ctx, `SELECT id FROM app_groups WHERE canonical_name = ? FOR UPDATE`, name).Scan(&id); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			t.Error(rollbackErr)
		}
		t.Fatal(err)
	}

	return tx
}

// The fixture user can see its own sessions without PROCESS privileges.
func waitForGroupContenders(ctx context.Context, barrier *sql.Tx, statement string, want int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		var waiting int
		err := barrier.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.processlist
			WHERE db = DATABASE() AND id <> CONNECTION_ID() AND info LIKE ?`, statement).Scan(&waiting)
		if err != nil || waiting == want {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("only %d ticket operations reached the group lock: %w", waiting, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (q *queueScenario) testExpiry(t *testing.T) {
	setOperationTime(q.repo, q.now.Add(-time.Hour))
	holder := queueRequest("expiry", "holder", "", claims.Prod)
	holder.ExpiresAt = &q.now
	q.acquired(t, q.holder, holder)
	short := queueRequest("expiry", "short", "", claims.Prod)
	short.WaitTimeout = 30 * time.Minute
	timedOut := q.queued(t, q.first, short)
	first := queueRequest("expiry", "first", "", claims.Prod)
	first.WaitTimeout = 2 * time.Hour
	unclaimed := q.queued(t, q.first, first)
	second := queueRequest("expiry", "second", "", claims.Prod)
	second.WaitTimeout = 2 * time.Hour
	next := q.queued(t, q.second, second)

	// A GET at the deadline must not return a terminal result that an
	// in-flight promotion can reverse after the caller stops polling.
	setOperationTime(q.repo, q.now.Add(-30*time.Minute))
	q.ticket(t, q.first, timedOut, "get", "expired")
	q.stored(t, timedOut, "expired")

	setOperationTime(q.repo, q.now)
	if err := q.repo.PromoteDue(q.ctx); err != nil {
		t.Fatal(err)
	}
	q.stored(t, timedOut, "expired")
	q.stored(t, unclaimed, "granted")
	q.stored(t, next, "queued")
	q.ticket(t, q.first, timedOut, "ack", "expired")

	deadline := q.now.Add(5 * time.Minute)
	var expires string
	if err := q.db.QueryRowContext(q.ctx, `SELECT DATE_FORMAT(c.expires_at, '%Y-%m-%d %H:%i:%s.%f') FROM claims c JOIN claim_queue q ON c.id = q.claim_id WHERE q.ticket_id = ?`, unclaimed).Scan(&expires); err != nil || expires != datetimeArg(deadline) {
		t.Fatalf("unacknowledged grant expires at %q, want %s: %v", expires, deadline, err)
	}
	// The worker selects due groups using MySQL time, not the transaction clock.
	if _, err := q.db.ExecContext(q.ctx, `UPDATE queue_schedule s JOIN app_groups g ON g.id = s.group_id
		SET s.wake_at = UTC_TIMESTAMP(6) WHERE g.canonical_name = 'expiry' AND s.wake_at = ?`, datetimeArg(deadline)); err != nil {
		t.Fatal(err)
	}
	setOperationTime(q.repo, deadline)
	if err := q.repo.PromoteDue(q.ctx); err != nil {
		t.Fatal(err)
	}
	q.stored(t, unclaimed, "expired")
	q.stored(t, next, "granted")
	q.ticket(t, q.first, unclaimed, "ack", "expired")
	q.ticket(t, q.second, next, "ack", "acquired")
}

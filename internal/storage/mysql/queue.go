package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/beeemT/claimy/internal/claims"
)

const (
	queued     = "queued"
	granted    = "granted"
	acquired   = "acquired"
	expired    = "expired"
	ackWindow  = 5 * time.Minute
	grantBatch = 32
)

func enqueue(ctx context.Context, tx *sql.Tx, actor claims.Actor, request claims.AcquireRequest, plan acquirePlan, groupID uint64, appID *uint64, now time.Time, conflicts []claims.Conflict, result *claims.AcquireResult) error {
	id, err := newClaimID()
	if err != nil {
		return err
	}
	identity, err := json.Marshal(actor)
	if err != nil {
		return err
	}
	deadline := now.Add(request.WaitTimeout)
	var expiry any
	if request.ExpiresAt != nil {
		expiry = datetimeArg(*request.ExpiresAt)
		if request.ExpiresAt.Before(deadline) {
			deadline = *request.ExpiresAt
		}
	}
	*result = claims.AcquireResult{Ticket: &claims.QueueTicket{TicketID: id, Status: queued}}
	key := plan.key
	if err = saveResult(ctx, tx, actor, key, request.PayloadHash, queued, nil, *result, now, resultRetention(deadline)); err != nil {
		return err
	}
	environments := string(plan.environments[0])
	if len(plan.environments) == 2 {
		environments += "," + string(plan.environments[1])
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO claim_queue
		(ticket_id, group_id, app_id, environments, actor_json, principal_kind, principal_issuer, principal_id, request_id, wait_until, requested_expires_at, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued')`,
		id, groupID, nullableUint64(appID), environments, identity, key.kind, key.issuer, key.principal, key.requestID, datetimeArg(deadline), expiry)
	if err != nil {
		return err
	}
	wake := deadline
	for _, conflict := range conflicts {
		if conflict.ExpiresAt.Before(wake) {
			wake = conflict.ExpiresAt
		}
	}
	at := datetimeArg(wake)
	_, err = tx.ExecContext(ctx, `INSERT INTO queue_schedule (group_id, wake_at) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE wake_at = IF(wake_at IS NULL OR wake_at > ?, ?, wake_at)`, groupID, at, at, at)

	return err
}

// PromoteDue visits only groups with a pending deadline. Every replica can run it:
// the same permanent group lock serializes promotion, release, ACK and acquisition.
func (r *Repository) PromoteDue(ctx context.Context) error {
	var ids []uint64
	if err := r.client.Select(ctx, &ids, `SELECT group_id FROM queue_schedule WHERE wake_at <= UTC_TIMESTAMP(6) ORDER BY wake_at`); err != nil {
		return storageError(err)
	}
	var failures error
	// Give each due group one batch per round. Only committed batches with
	// another eligible waiter get a turn in the next round.
	for len(ids) > 0 {
		next := ids[:0]
		for _, id := range ids {
			more, err := r.promoteDueBatch(ctx, id)
			if err != nil {
				failures = errors.Join(failures, operationError(err))
			} else if more {
				next = append(next, id)
			}
			if ctx.Err() != nil {
				return failures
			}
		}
		ids = next
	}

	return failures
}

func (r *Repository) promoteDueBatch(ctx context.Context, id uint64) (bool, error) {
	var more bool
	err := r.withQueueTransaction(ctx, func(tx *sql.Tx, changed *ticketChanges) error {
		more = false // A retry can skip a group locked by another worker.
		var locked uint64
		err := tx.QueryRowContext(ctx, `SELECT g.id FROM app_groups g JOIN queue_schedule s ON s.group_id = g.id
			WHERE g.id = ? AND s.wake_at <= UTC_TIMESTAMP(6) FOR UPDATE SKIP LOCKED`, id).Scan(&locked)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now, err := r.operationTime(ctx, tx)
		if err != nil {
			return err
		}
		err = promoteEligible(ctx, tx, locked, now, changed)
		more = changed.more

		return err
	})

	return more, err
}

func promoteAfterRelease(ctx context.Context, tx *sql.Tx, groupID uint64, now time.Time, changed *ticketChanges) error {
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM queue_schedule WHERE group_id = ? AND wake_at IS NOT NULL)`, groupID).Scan(&pending); err != nil || !pending {
		return err
	}

	return promoteEligible(ctx, tx, groupID, now, changed)
}

// Only the oldest *eligible* request has priority. Each new grant can only add
// blockers, so the cursor never needs to revisit a skipped request in this pass.
func promoteEligible(ctx context.Context, tx *sql.Tx, groupID uint64, now time.Time, changed *ticketChanges) error {
	at := datetimeArg(now)
	// Keep every locking scan on (group_id, status, seq). A primary-key
	// walk for ORDER BY seq also locks interleaved tickets of other groups.
	_, err := tx.ExecContext(ctx, `UPDATE claim_queue q FORCE INDEX (idx_queue_order) LEFT JOIN claims c ON c.id = q.claim_id
		SET q.status = 'expired' WHERE q.group_id = ? AND
		((q.status = 'queued' AND q.wait_until <= ?) OR (q.status = 'granted' AND (c.released_at IS NOT NULL OR c.expires_at <= ?)))`, groupID, at, at)
	if err != nil {
		return err
	}
	var cursor uint64
	for grants := 0; ; grants++ {
		var candidate queueCandidate
		err = tx.QueryRowContext(ctx, `SELECT q.seq, q.ticket_id, q.app_id, q.actor_json, q.environments,
			DATE_FORMAT(q.requested_expires_at, '%Y-%m-%d %H:%i:%s.%f')
			FROM claim_queue q FORCE INDEX (idx_queue_order) WHERE q.group_id = ? AND q.status = 'queued' AND q.seq > ?
			AND NOT EXISTS (SELECT 1 FROM claims c JOIN claim_environments ce ON ce.claim_id = c.id
				WHERE c.group_id = q.group_id AND c.released_at IS NULL AND c.expires_at > ?
				AND c.owner_email <> q.actor_json->>'$.Email'
				AND (q.app_id IS NULL OR c.app_id IS NULL OR q.app_id = c.app_id)
				AND FIND_IN_SET(ce.environment, q.environments) > 0)
			ORDER BY q.seq LIMIT 1 FOR UPDATE`, groupID, cursor, at).Scan(&cursor, &candidate.id, &candidate.appID, &candidate.identity, &candidate.environments, &candidate.expiry)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if grants == grantBatch {
			// Commit this batch and leave the group immediately due. Another
			// writer or the expiry worker can continue after the lock is free.
			changed.more = true
			_, err = tx.ExecContext(ctx, `UPDATE queue_schedule SET wake_at = ? WHERE group_id = ?`, at, groupID)

			return err
		}
		if err = candidate.grant(ctx, tx, groupID, now); err != nil {
			return err
		}
		changed.ids = append(changed.ids, candidate.id)
	}

	// A future wake is needed only while there are waiters or unacknowledged grants.
	_, err = tx.ExecContext(ctx, `UPDATE queue_schedule SET wake_at = LEAST(
		(SELECT MIN(IF(q.status = 'queued', q.wait_until, c.expires_at)) FROM claim_queue q FORCE INDEX (idx_queue_order) LEFT JOIN claims c ON c.id = q.claim_id
		 WHERE q.group_id = ? AND q.status IN ('queued','granted')),
		(SELECT MIN(expires_at) FROM claims WHERE group_id = ? AND released_at IS NULL AND expires_at > ?)) WHERE group_id = ?`, groupID, groupID, at, groupID)

	return err
}

type queueCandidate struct {
	id           string
	appID        *uint64
	identity     []byte
	environments string
	expiry       sql.NullString
}

func (q queueCandidate) grant(ctx context.Context, tx *sql.Tx, groupID uint64, now time.Time) error {
	var actor claims.Actor
	if err := json.Unmarshal(q.identity, &actor); err != nil {
		return err
	}
	source, gitlab, err := sourceForActor(actor)
	if err != nil {
		return err
	}
	plan := acquirePlan{source: source, gitlab: gitlab}
	for env := range strings.SplitSeq(q.environments, ",") {
		plan.environments = append(plan.environments, claims.Environment(env))
	}
	deadline := now.Add(ackWindow)
	if q.expiry.Valid && q.expiry.String < datetimeArg(deadline) {
		deadline, err = parseDatabaseTime(q.expiry.String)
		if err != nil {
			return err
		}
	}
	claimID, err := newClaimID()
	if err != nil {
		return err
	}
	if err = insertClaim(ctx, tx, actor, plan, groupID, q.appID, claimID, deadline, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE claim_queue q JOIN request_results r USING (principal_kind, principal_issuer, principal_id, request_id)
		SET q.status = 'granted', q.claim_id = ?, r.claim_id = ?, r.retain_until = ? WHERE q.ticket_id = ?`, claimID, claimID, datetimeArg(resultRetention(deadline)), q.id)

	return err
}

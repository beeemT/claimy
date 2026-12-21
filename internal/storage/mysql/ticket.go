package mysql

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/beeemT/claimy/internal/claims"
)

// Notifications are hints, not ownership. Subscribe before reading to avoid
// missing a commit, and re-read for grants made by another server.
type ticketWaiters struct {
	mu   sync.Mutex
	byID map[string]map[chan struct{}]struct{}
}

func (w *ticketWaiters) subscribe(id string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	w.mu.Lock()
	if w.byID == nil {
		w.byID = make(map[string]map[chan struct{}]struct{})
	}
	if w.byID[id] == nil {
		w.byID[id] = make(map[chan struct{}]struct{})
	}
	w.byID[id][ch] = struct{}{}
	w.mu.Unlock()

	return ch, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.byID[id], ch)
		if len(w.byID[id]) == 0 {
			delete(w.byID, id)
		}
	}
}

type ticketChanges struct {
	ids  []string
	more bool
}

func (r *Repository) withQueueTransaction(ctx context.Context, fn func(*sql.Tx, *ticketChanges) error) error {
	var changed ticketChanges
	err := r.withTransaction(ctx, false, func(tx *sql.Tx) error {
		changed = ticketChanges{ids: changed.ids[:0]}

		return fn(tx, &changed)
	})
	if err != nil || len(changed.ids) == 0 {
		return err
	}
	r.waiters.mu.Lock()
	defer r.waiters.mu.Unlock()
	for _, id := range changed.ids {
		for ch := range r.waiters.byID[id] {
			close(ch)
		}
		delete(r.waiters.byID, id)
	}

	return nil
}

// Ticket never holds a database connection while waiting for a grant.
func (r *Repository) Ticket(ctx context.Context, actor claims.Actor, req claims.TicketRequest) (claims.QueueTicket, error) {
	if req.Action != "get" {
		if err := r.mutateTicket(ctx, actor, req); err != nil {
			return claims.QueueTicket{}, operationError(err)
		}
	}
	if req.Wait == 0 {
		ticket, _, err := r.readTicket(ctx, req, actor.Email)

		return ticket, err
	}
	until := time.Now().Add(req.Wait)
	ch, unsubscribe := r.waiters.subscribe(req.TicketID)
	defer unsubscribe()
	for {
		ticket, left, err := r.readTicket(ctx, req, actor.Email)
		if err != nil || ticket.Status != queued || !time.Now().Before(until) {
			return ticket, err
		}
		select {
		case <-ctx.Done():
			return claims.QueueTicket{}, ctx.Err()
		case <-ch:
			ticket, _, err = r.readTicket(ctx, req, actor.Email)

			return ticket, err
		case <-time.After(min(left, time.Until(until), 2*time.Second)):
		}
	}
}

type ticketSnapshot struct {
	GroupID   uint64 `db:"group_id"`
	Status    string `db:"status"`
	Remaining int64  `db:"remaining"`
	Active    bool   `db:"active"`
	Response  []byte `db:"response_json"`
}

const ticketOwner = `q.ticket_id = ? AND q.principal_kind = ? AND q.principal_issuer = ? AND q.principal_id = ?
	AND q.actor_json->>'$.Email' = ?`

func (r *Repository) loadTicket(ctx context.Context, req claims.TicketRequest, email string, row *ticketSnapshot) error {
	p := req.Principal
	err := r.client.Get(ctx, row, `SELECT q.group_id, q.status, TIMESTAMPDIFF(MICROSECOND, UTC_TIMESTAMP(6), q.wait_until) AS remaining,
		(c.id IS NOT NULL AND c.released_at IS NULL AND c.expires_at > UTC_TIMESTAMP(6)) AS active, r.response_json
		FROM claim_queue q LEFT JOIN claims c ON c.id = q.claim_id
		LEFT JOIN request_results r ON q.status = 'acquired' AND r.principal_kind = q.principal_kind
			AND r.principal_issuer = q.principal_issuer AND r.principal_id = q.principal_id AND r.request_id = q.request_id
		WHERE `+ticketOwner, req.TicketID, p.Kind, p.Issuer, p.ID, email)
	if errors.Is(err, sql.ErrNoRows) {
		return claims.NewError(claims.NotFound, "ticket not found")
	}
	if err != nil {
		return storageError(err)
	}

	return nil
}

func (r *Repository) readTicket(ctx context.Context, req claims.TicketRequest, email string) (claims.QueueTicket, time.Duration, error) {
	var row ticketSnapshot
	if err := r.loadTicket(ctx, req, email, &row); err != nil {
		return claims.QueueTicket{}, 0, err
	}
	// A promotion or ACK can still commit with a pre-deadline timestamp.
	// Serialize apparent expiry with it before returning a terminal result.
	if (row.Status == queued && row.Remaining <= 0) || (row.Status == granted && !row.Active) {
		err := r.withQueueTransaction(ctx, func(tx *sql.Tx, changed *ticketChanges) error {
			now, err := r.lockExistingGroupAndTime(ctx, tx, row.GroupID)
			if err != nil {
				return err
			}

			return promoteEligible(ctx, tx, row.GroupID, now, changed)
		})
		if err != nil {
			return claims.QueueTicket{}, 0, operationError(err)
		}
		if err = r.loadTicket(ctx, req, email, &row); err != nil {
			return claims.QueueTicket{}, 0, err
		}
	}
	ticket := claims.QueueTicket{TicketID: req.TicketID, Status: row.Status}
	if row.Status == acquired {
		var result claims.AcquireResult
		if err := decodeEnvelope(row.Response, &result); err != nil {
			return claims.QueueTicket{}, 0, storageError(err)
		}
		ticket.Claim = result.Claim
		ticket.Claim.ActiveNow = row.Active
	}

	return ticket, time.Duration(row.Remaining) * time.Microsecond, nil
}

func (r *Repository) mutateTicket(ctx context.Context, actor claims.Actor, req claims.TicketRequest) error {
	var groupID uint64
	p := req.Principal
	err := r.client.Get(ctx, &groupID, `SELECT group_id FROM claim_queue q WHERE `+ticketOwner, req.TicketID, p.Kind, p.Issuer, p.ID, actor.Email)
	if errors.Is(err, sql.ErrNoRows) {
		return claims.NewError(claims.NotFound, "ticket not found")
	}
	if err != nil {
		return err
	}

	return r.withQueueTransaction(ctx, func(tx *sql.Tx, changed *ticketChanges) error {
		now, err := r.lockExistingGroupAndTime(ctx, tx, groupID)
		if err != nil {
			return err
		}

		return changeTicket(ctx, tx, req, actor, groupID, now, changed)
	})
}

func changeTicket(ctx context.Context, tx *sql.Tx, req claims.TicketRequest, actor claims.Actor, groupID uint64, now time.Time, changed *ticketChanges) error {
	var status string
	var claimID, expiry sql.NullString
	var timedOut bool
	err := tx.QueryRowContext(ctx, `SELECT status, claim_id, wait_until <= ?, DATE_FORMAT(requested_expires_at, '%Y-%m-%d %H:%i:%s.%f')
			FROM claim_queue WHERE ticket_id = ? FOR UPDATE`, datetimeArg(now), req.TicketID).Scan(&status, &claimID, &timedOut, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return claims.NewError(claims.NotFound, "ticket not found")
	}
	if err != nil {
		return err
	}
	switch status {
	case queued:
		if timedOut {
			return promoteEligible(ctx, tx, groupID, now, changed)
		}
		if req.Action == "ack" {
			return claims.NewError(claims.ConflictError, "ticket has not been granted")
		}
	case granted:
		return changeGrant(ctx, tx, req, actor, claimID.String, expiry, now, changed)
	default:
		return nil
	}

	return cancelTicket(ctx, tx, req.TicketID, changed)
}

func cancelTicket(ctx context.Context, tx *sql.Tx, id string, changed *ticketChanges) error {
	if _, err := tx.ExecContext(ctx, `UPDATE claim_queue SET status = 'cancelled' WHERE ticket_id = ?`, id); err != nil {
		return err
	}
	changed.ids = append(changed.ids, id)

	return nil
}

func changeGrant(ctx context.Context, tx *sql.Tx, req claims.TicketRequest, actor claims.Actor, id string, expiry sql.NullString, now time.Time, changed *ticketChanges) error {
	record, err := loadClaim(ctx, tx, id, true)
	if err != nil {
		return err
	}
	if record.ReleasedAt.Valid || !record.Claim.ExpiresAt.After(now) {
		return promoteEligible(ctx, tx, record.GroupID, now, changed)
	}
	if req.Action == "ack" {
		return acknowledge(ctx, tx, actor, record, expiry, now)
	}
	if err = recordRelease(ctx, tx, actor, &record, now); err != nil {
		return err
	}
	if err = cancelTicket(ctx, tx, req.TicketID, changed); err != nil {
		return err
	}

	return promoteEligible(ctx, tx, record.GroupID, now, changed)
}

func acknowledge(ctx context.Context, tx *sql.Tx, actor claims.Actor, record claimRecord, expiry sql.NullString, now time.Time) error {
	var final time.Time
	var err error
	if expiry.Valid {
		final, err = parseDatabaseTime(expiry.String)
	} else {
		final, err = claims.DefaultExpiry(now)
	}
	if err != nil {
		return err
	}
	if !record.Claim.ExpiresAt.Equal(final) {
		if err = recordExpiry(ctx, tx, actor, &record, now, final); err != nil {
			return err
		}
	}
	record.Claim.ActiveNow = true
	response, err := newEnvelope(actor, claims.AcquireResult{Acquired: true, Claim: &record.Claim})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE claim_queue q JOIN request_results r USING (principal_kind, principal_issuer, principal_id, request_id)
		SET q.status = 'acquired', r.outcome = 'acquired', r.response_json = ? WHERE q.claim_id = ?`, response, record.Claim.ID)

	return err
}

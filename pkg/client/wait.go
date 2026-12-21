package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
)

const (
	ticketQueued   = "queued"
	ticketGranted  = "granted"
	ticketAcquired = "acquired"
	getTicket      = "get ticket"
)

// WaitError reports a queue ticket that expired or was cancelled without a claim.
type WaitError struct {
	Ticket QueueTicket
}

func (e *WaitError) Error() string {
	return fmt.Sprintf("client: queue ticket %s %s", e.Ticket.TicketId, e.Ticket.Status)
}

func acquireClaim(ctx context.Context, generated *ClientWithResponses, request AcquireRequest) (*AcquireClaimResponse, error) {
	if request.WaitTimeout == nil {
		return generated.AcquireClaimWithResponse(ctx, request)
	}
	if wait, err := time.ParseDuration(*request.WaitTimeout); err != nil || wait < time.Microsecond {
		return nil, errors.New("waitTimeout must be a duration of at least 1us")
	}

	return waitRequest(ctx, func() (*AcquireClaimResponse, error) {
		return generated.AcquireClaimWithResponse(ctx, request)
	})
}

func (a *API) waitForTicket(ctx context.Context, id uuid.UUID) (*AcquireResponse, error) {
	wait := a.pollWait.String()
	params := &GetTicketParams{Wait: &wait}
	for {
		ticket, err := a.pollTicket(ctx, id, params)
		if err == nil && ticket.Status == ticketGranted {
			ticket, err = a.ackTicket(ctx, id)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, a.cancelWait(ctx, id)
			}

			return nil, err
		}
		switch ticket.Status {
		case ticketQueued:
			continue
		case ticketAcquired:
			return &AcquireResponse{Acquired: true, Claim: ticket.Claim}, nil
		default:
			return nil, &WaitError{Ticket: *ticket}
		}
	}
}

func (a *API) pollTicket(ctx context.Context, id uuid.UUID, params *GetTicketParams) (*QueueTicket, error) {
	response, err := waitRequest(ctx, func() (*GetTicketResponse, error) {
		return a.client.GetTicketWithResponse(ctx, id, params)
	})
	if err != nil {
		return nil, requestFailure(getTicket, err)
	}

	return readTicket(getTicket, id, response.HTTPResponse, response.Body, response.JSON200)
}

func (a *API) ackTicket(ctx context.Context, id uuid.UUID) (*QueueTicket, error) {
	response, err := waitRequest(ctx, func() (*AckTicketResponse, error) {
		return a.client.AckTicketWithResponse(ctx, id)
	})
	if err != nil {
		return nil, requestFailure("ack ticket", err)
	}

	return readTicket("ack ticket", id, response.HTTPResponse, response.Body, response.JSON200)
}

func (a *API) cancelWait(ctx context.Context, id uuid.UUID) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	response, err := a.client.CancelTicketWithResponse(cleanup, id)
	if err != nil {
		return errors.Join(ctx.Err(), requestFailure("cancel ticket", err))
	}
	ticket, err := readTicket("cancel ticket", id, response.HTTPResponse, response.Body, response.JSON200)
	if err != nil {
		return errors.Join(ctx.Err(), err)
	}
	if ticket.Status == ticketAcquired {
		return fmt.Errorf("%w: claim %s was already acknowledged", ctx.Err(), ticket.Claim.Id)
	}

	return ctx.Err()
}

func readTicket(operation string, id uuid.UUID, response *http.Response, body []byte, ticket *QueueTicket) (*QueueTicket, error) {
	if err := responseFailure(response, body, nil); err != nil {
		return nil, err
	}
	if ticket == nil || ticket.TicketId != id || (ticket.Status != ticketAcquired && ticket.Claim != nil) {
		return nil, responseBodyError(operation, response, body)
	}
	switch ticket.Status {
	case ticketQueued, ticketGranted:
		if operation != getTicket {
			return nil, responseBodyError(operation, response, body)
		}
	case ticketAcquired:
		if err := validateMutationResponse(body, ticket.Claim, operation); err != nil {
			return nil, err
		}
	case "expired", "cancelled":
	default:
		return nil, responseBodyError(operation, response, body)
	}

	return ticket, nil
}

// Wait operations are idempotent by request or ticket ID, even if a response was lost.
func waitRequest[T interface{ StatusCode() int }](ctx context.Context, send func() (T, error)) (T, error) {
	for delay := 250 * time.Millisecond; ; delay *= 2 {
		if err := ctx.Err(); err != nil {
			var zero T

			return zero, err
		}
		response, err := send()
		if delay > 4*time.Second || !transientFailure(response, err) {
			return response, err
		}
		select {
		case <-ctx.Done():
			return response, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func transientFailure(response interface{ StatusCode() int }, err error) bool {
	if err != nil {
		var network *net.OpError
		var timeout net.Error

		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network) || (errors.As(err, &timeout) && timeout.Timeout())
	}
	switch response.StatusCode() {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

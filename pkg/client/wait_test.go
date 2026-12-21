package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

const (
	testTicketID = "11111111-1111-4111-8111-111111111111"
	ticketPath   = "/v1/queue/" + testTicketID
	queuedBody   = `{"ticketId":"` + testTicketID + `","status":"queued"}`
	grantedBody  = `{"ticketId":"` + testTicketID + `","status":"granted"}`
	acquiredBody = `{"ticketId":"` + testTicketID + `","status":"acquired","claim":{"id":"22222222-2222-4222-8222-222222222222","activeNow":true}}`
)

func waitingAcquire() AcquireRequest {
	wait := "30m"

	return AcquireRequest{Group: "payments", Environments: []Environment{Sandbox}, RequestId: "same-key", WaitTimeout: &wait}
}

func TestAcquireResumesAfterLostEnqueuePollAndAckResponses(t *testing.T) {
	var posts, polls, acks atomic.Int32
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/claims/acquire":
			var request AcquireRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.RequestId != "same-key" || request.WaitTimeout == nil || *request.WaitTimeout != "30m" {
				t.Errorf("unexpected acquire request: %+v (%v)", request, err)
			}
			if posts.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusAccepted)
			writeResponse(t, w, []byte(queuedBody))
		case "GET " + ticketPath:
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(http.StatusBadGateway)
			case 2:
				writeResponse(t, w, []byte(queuedBody))
			default:
				writeResponse(t, w, []byte(grantedBody))
			}
		case "POST " + ticketPath + "/ack":
			switch acks.Add(1) {
			case 1:
				panic(http.ErrAbortHandler)
			case 2:
				// The ACK can commit before the server reads back its result.
				w.WriteHeader(http.StatusInternalServerError)
				writeResponse(t, w, []byte(`{"error":{"code":"storage_error","status":500}}`))

				return
			}
			writeResponse(t, w, []byte(acquiredBody))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	result, err := api.Acquire(t.Context(), waitingAcquire())
	if err != nil || !result.Acquired || result.Claim == nil || !result.Claim.ActiveNow {
		t.Fatalf("acquire = %+v, %v", result, err)
	}
	if posts.Load() != 2 || polls.Load() != 3 || acks.Load() != 3 {
		t.Fatalf("unexpected acquire/poll/ack attempts: %d/%d/%d", posts.Load(), polls.Load(), acks.Load())
	}
}

type lostWaitResponse struct {
	name, path string
	status     int
	body       string
	shortRead  bool
}

func TestAcquireReplaysIncompleteWaitResponses(t *testing.T) {
	const enqueue, ack = "/v1/claims/acquire", ticketPath + "/ack"
	for _, tc := range []lostWaitResponse{
		{"truncated enqueue JSON", enqueue, http.StatusAccepted, `{"ticketId":"111`, false},
		{"missing enqueue body and content type", enqueue, http.StatusAccepted, "", false},
		{"overloaded gateway", ticketPath, http.StatusServiceUnavailable, "overloaded", false},
		{"rate limited", ticketPath, http.StatusTooManyRequests, "", false},
		{"short ACK read", ack, http.StatusOK, `{"ticketId":`, true},
		{"truncated ACK JSON", ack, http.StatusOK, `{"ticketId":"` + testTicketID + `","status":"acquired"`, false},
		{"empty ACK JSON", ack, http.StatusOK, "", false},
		{"malformed server error after ACK", ack, http.StatusInternalServerError, "gateway error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			api := testAPI(t, tc.handler(t, &attempts))
			result, err := api.Acquire(t.Context(), waitingAcquire())
			if err != nil || !result.Acquired || result.Claim == nil || !result.Claim.ActiveNow || attempts.Load() != 2 {
				t.Fatalf("acquire = %+v, %v; attempts = %d", result, err, attempts.Load())
			}
		})
	}
}

func (lost lostWaitResponse) handler(t *testing.T, attempts *atomic.Int32) http.HandlerFunc {
	const enqueue = "/v1/claims/acquire"

	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == enqueue {
			var req AcquireRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestId != "same-key" {
				t.Errorf("unexpected acquire request: %+v (%v)", req, err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == lost.path && attempts.Add(1) == 1 {
			if lost.path == enqueue && lost.body == "" {
				w.Header().Del("Content-Type")
			}
			if lost.shortRead {
				w.Header().Set("Content-Length", "100")
			}
			w.WriteHeader(lost.status)
			writeResponse(t, w, []byte(lost.body))

			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST " + enqueue:
			w.WriteHeader(http.StatusAccepted)
			writeResponse(t, w, []byte(queuedBody))
		case "GET " + ticketPath:
			writeResponse(t, w, []byte(grantedBody))
		case "POST " + ticketPath + "/ack":
			writeResponse(t, w, []byte(acquiredBody))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}
}

func TestAcquireDoesNotReplayPermanentOrNonWaitingFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wait   bool
		status int
		body   string
	}{
		{"invalid ticket ID", true, http.StatusAccepted, `{"ticketId":"invalid","status":"queued"}`},
		{"malformed JSON", true, http.StatusAccepted, `{"ticketId":!}`},
		{"truncated unauthorized response", true, http.StatusUnauthorized, `{"error":`},
		{"no wait", false, http.StatusOK, `{"acquired":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			api := testAPI(t, func(w http.ResponseWriter, _ *http.Request) {
				if attempts.Add(1) > 1 {
					w.WriteHeader(http.StatusBadRequest)

					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.status == http.StatusUnauthorized {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.status)
				writeResponse(t, w, []byte(tc.body))
			})
			req := waitingAcquire()
			if !tc.wait {
				req.WaitTimeout = nil
			}
			result, err := api.Acquire(t.Context(), req)
			if err == nil || result != nil || attempts.Load() != 1 {
				t.Fatalf("acquire = %+v, %v; attempts = %d", result, err, attempts.Load())
			}
		})
	}
}

func TestAcquireCancellationDeletesKnownTicket(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var deleted atomic.Bool
	api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/claims/acquire":
			w.WriteHeader(http.StatusAccepted)
			writeResponse(t, w, []byte(queuedBody))
		case "GET " + ticketPath:
			cancel()
			<-r.Context().Done()
		case "DELETE " + ticketPath:
			deleted.Store(true)
			writeResponse(t, w, []byte(`{"ticketId":"`+testTicketID+`","status":"cancelled"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	result, err := api.Acquire(ctx, waitingAcquire())
	if result != nil || !errors.Is(err, context.Canceled) || !deleted.Load() {
		t.Fatalf("acquire = %+v, %v; ticket deleted = %t", result, err, deleted.Load())
	}
}

func TestAcquireRejectsInvalidQueueResponses(t *testing.T) {
	for _, tc := range []struct{ name, enqueue, poll, ack string }{
		{"unsolicited grant", grantedBody, "", ""},
		{"missing ID", `{"status":"queued"}`, "", ""},
		{"wrong ticket", queuedBody, `{"ticketId":"22222222-2222-4222-8222-222222222222","status":"granted"}`, ""},
		{"unknown status", queuedBody, `{"ticketId":"` + testTicketID + `","status":"unknown"}`, ""},
		{"claim before ack", queuedBody, `{"ticketId":"` + testTicketID + `","status":"granted","claim":{}}`, ""},
		{"unconfirmed ack", queuedBody, grantedBody, grantedBody},
		{"no claim", queuedBody, grantedBody, `{"ticketId":"` + testTicketID + `","status":"acquired"}`},
		{"no activeNow", queuedBody, grantedBody, `{"ticketId":"` + testTicketID + `","status":"acquired","claim":{"id":"22222222-2222-4222-8222-222222222222"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := ""
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/claims/acquire":
					w.WriteHeader(http.StatusAccepted)
					body = tc.enqueue
				case "GET " + ticketPath:
					body = tc.poll
				case "POST " + ticketPath + "/ack":
					body = tc.ack
				}
				if body == "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				writeResponse(t, w, []byte(body))
			})
			result, err := api.Acquire(t.Context(), waitingAcquire())
			var terminal *WaitError
			if result != nil || err == nil || errors.As(err, &terminal) {
				t.Fatalf("acquire = %+v, %v; want invalid response", result, err)
			}
		})
	}
}

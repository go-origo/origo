package webhook

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/job"
)

const (
	deliverJob = "webhook.deliver"

	// failingFor is how long an endpoint may go without a success before the next delivery
	// that is given up disables it.
	failingFor    = 5 * 24 * time.Hour
	maxRetryAfter = 24 * time.Hour
	maxResponse   = 1 << 10
	recordTimeout = 10 * time.Second
	// lostAfter is how late an attempt may be before Prune takes its job for lost.
	lostAfter = 7 * 24 * time.Hour
	// redeliverAfter is how late a first attempt may be before Redeliver queues another job
	// for it. It is shorter than lostAfter, since the job it replaces does nothing.
	redeliverAfter = time.Hour
)

// waits are those before each retry, the example of the specification.
var waits = []time.Duration{
	5 * time.Second, 5 * time.Minute, 30 * time.Minute,
	2 * time.Hour, 5 * time.Hour, 10 * time.Hour, 14 * time.Hour, 20 * time.Hour, 24 * time.Hour,
}

var maxAttempts = len(waits) + 1

// jobOptions are for failures of the app, such as a database that is down: an endpoint that
// fails is retried with a new job.
func jobOptions(queue string) job.Options {
	return job.Options{
		Queue: queue, Attempts: 10,
		Backoff: []time.Duration{10 * time.Second, time.Minute, 10 * time.Minute, time.Hour},
	}
}

// Status is the state of a delivery.
type Status string

// The states of a delivery.
const (
	Pending   Status = "pending"   // waits for its first or next attempt
	Succeeded Status = "succeeded" // the endpoint answered with a 2xx status
	Failed    Status = "failed"    // given up
)

// Delivery is an event sent to one endpoint, with its last attempt.
type Delivery struct {
	ID string `json:"id"`
	// MessageID is the webhook-id header, the same for all the endpoints that got the event.
	MessageID string `json:"message_id"`
	Type      string `json:"type"`
	Status    Status `json:"status"`
	Attempts  int    `json:"attempts"`
	// ResponseStatus is nil when there was no answer, and Error says why.
	ResponseStatus *int `json:"response_status"`
	// Response is the start of the answer, at most 1 KiB, without control characters. The
	// server of the customer wrote it: escape it in a page.
	Response      string        `json:"response"`
	Error         string        `json:"error"`
	Duration      time.Duration `json:"duration"`
	AttemptedAt   *time.Time    `json:"attempted_at"`
	NextAttemptAt *time.Time    `json:"next_attempt_at"`
	CreatedAt     time.Time     `json:"created_at"`
}

// Event is the typed name of an event for customers: letters, digits and _, in parts with a
// full stop between them, such as "order.paid". Declare it once, next to its data. Customers
// rely on both, so add fields but don't rename them.
type Event[T any] string

// Name returns the name of the event, the type of its messages.
func (e Event[T]) Name() string { return string(e) }

// Send stores a delivery of data to each endpoint of owner that has the event, and queues
// it. An owner without one gets nothing. Inside db.Transaction it joins the transaction. The
// message is JSON, {"type", "timestamp", "data"}; keep data small, and nothing in it that the
// customer may not see.
func (e Event[T]) Send(ctx context.Context, owner string, data T) error {
	st, dbctx, err := from(ctx, owner)
	if err != nil {
		return err
	}
	name := string(e)
	if !validEvent(name) {
		return fmt.Errorf("webhook: %q can't be the name of an event: use letters, digits and _, in parts with a full stop between them", name)
	}
	at := now(ctx)
	encoded, err := channel.MarshalJSON(data)
	if err != nil {
		return fmt.Errorf("webhook: encode the data of %s: %w", name, err)
	}
	if fake := st.cfg.fake; fake != nil {
		record := func(ctx context.Context) error { return fake.Record(ctx, owner, name, data) }
		if tx := commit.From(ctx); tx != nil {
			return tx.Defer(ctx, record)
		}
		return record(ctx)
	}
	payload, err := channel.MarshalJSON(struct {
		Type      string         `json:"type"`
		Timestamp time.Time      `json:"timestamp"`
		Data      jsontext.Value `json:"data"`
	}{name, at, encoded})
	if err != nil {
		return fmt.Errorf("webhook: encode %s: %w", name, err)
	}
	return send(dbctx, owner, name, at, payload)
}

func send(ctx context.Context, owner, event string, at time.Time, payload []byte) error {
	if err := joins(ctx); err != nil {
		return err
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		var eps []Endpoint
		err := db.Table(endpoints).Where(db.Eq("owner", owner), db.IsNull("disabled_at")).Select(endpointColumns...).OrderBy("id").Get(ctx, &eps)
		if err != nil {
			return err
		}
		eps = slices.DeleteFunc(eps, func(e Endpoint) bool { return !slices.Contains(e.Events, event) })
		if len(eps) == 0 {
			return nil
		}
		message := newID("msg_")
		err = db.Table(messages).Insert(ctx, db.Values{"id": message, "type": event, "payload": payload, "created_at": at})
		for _, e := range eps {
			if err != nil {
				return err
			}
			id := newID("dlv_")
			err = db.Table(deliveries).Insert(ctx, db.Values{
				"id": id, "message_id": message, "endpoint_id": e.ID, "status": Pending, "next_attempt_at": at, "created_at": at,
			})
			if err == nil {
				err = job.Dispatch(ctx, deliverJob, attempt{id, 1, at}, 0)
			}
		}
		return err
	})
}

// attempt is the input of the job.
type attempt struct {
	Delivery string `json:"delivery"`
	// Number counts from 1. The job does nothing once this attempt was recorded, so a job
	// that runs twice does not retry twice.
	Number int `json:"number"`
	// At is the next_attempt_at it was queued with. Redeliver changes that, so the job of an
	// attempt that it replaced does nothing.
	At time.Time `json:"at"`
}

// due is what an attempt needs.
type due struct {
	EndpointID     string
	URL            string
	Secret         []byte
	PreviousSecret []byte
	PreviousUntil  *time.Time
	DisabledAt     *time.Time
	MessageID      string
	Payload        []byte
}

func (a attempt) row() db.Builder {
	return db.Table(deliveries).Where(
		db.Eq(deliveries+".id", a.Delivery), db.Eq(deliveries+".status", Pending), db.Eq(deliveries+".attempts", a.Number-1),
		db.Eq(deliveries+".next_attempt_at", a.At))
}

func (st *state) deliver(ctx context.Context, in attempt) (core.NoOutput, core.NoErrors) {
	err := st.try(db.Connection(ctx, ""), in)
	return core.NoOutput{}, err
}

func (st *state) try(ctx context.Context, a attempt) error {
	var d due
	err := a.row().
		Join(endpoints, endpoints+".id", deliveries+".endpoint_id").
		Join(messages, messages+".id", deliveries+".message_id").
		Select(endpoints+".url", endpoints+".secret", endpoints+".previous_secret", endpoints+".previous_until", endpoints+".disabled_at",
			deliveries+".endpoint_id", deliveries+".message_id", messages+".payload").
		First(ctx, &d)
	if errors.Is(err, db.ErrNotFound) {
		return nil // deleted, sent again, or recorded by another run of this job
	}
	if err != nil {
		return err
	}
	if d.DisabledAt != nil {
		_, err := a.row().Update(ctx, db.Values{"status": Failed, "error": "the endpoint is disabled", "next_attempt_at": nil})
		return err
	}
	r, err := st.post(ctx, d)
	if err != nil {
		return err
	}
	// The endpoint may have used up the time of the job.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	return record(ctx, a, d, r)
}

// result is what an endpoint answered.
type result struct {
	status     int // 0 without an answer
	response   string
	err        string
	retryAfter time.Duration
	took       time.Duration
}

func (r result) ok() bool { return r.status >= 200 && r.status <= 299 }

// post sends a message. Its error is a problem of the app, not of the endpoint.
func (st *state) post(ctx context.Context, d due) (result, error) {
	secrets, err := d.secrets(ctx)
	if err != nil {
		return result{}, err
	}
	one, cancel := context.WithTimeout(ctx, st.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(one, http.MethodPost, d.URL, bytes.NewReader(d.Payload))
	if err != nil {
		return result{err: "the URL is invalid"}, nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "origo-webhook")
	start := time.Now()
	// Not core.Now: the receiver compares it with its own clock.
	if err := sign(req.Header, d.MessageID, start, d.Payload, secrets...); err != nil {
		return result{}, err
	}
	resp, err := st.client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return result{}, ctx.Err() // the worker stops: the job runs again
		}
		r := result{err: err.Error(), took: time.Since(start)}
		if one.Err() != nil {
			r.err = "no answer within " + st.cfg.Timeout.String()
		}
		return r, nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	return result{
		status: resp.StatusCode, response: clean(body), took: time.Since(start),
		retryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}, nil
}

// secrets returns those that sign, the current one first.
func (d due) secrets(ctx context.Context) ([]string, error) {
	sealed := [][]byte{d.Secret}
	if d.PreviousUntil != nil && core.Now(ctx).Before(*d.PreviousUntil) {
		sealed = append(sealed, d.PreviousSecret)
	}
	out := make([]string, len(sealed))
	for i, s := range sealed {
		plain, err := hash.Decrypt(ctx, s)
		if err != nil {
			return nil, fmt.Errorf("webhook: the secret of an endpoint: %w", err)
		}
		out[i] = string(plain)
	}
	return out, nil
}

// record stores the result of an attempt, queues the next one, and disables an endpoint that
// is gone or keeps failing. The answer of a URL that was replaced during the attempt says
// nothing of the endpoint: a 410 is then a failure like any other, and the next attempt goes
// to the new URL.
func record(ctx context.Context, a attempt, d due, r result) error {
	return db.Transaction(ctx, func(ctx context.Context) error {
		var e struct {
			Endpoint     `db:",embed"`
			Owner        string
			FailingSince *time.Time
		}
		row := db.Table(endpoints).Where(db.Eq("id", d.EndpointID))
		// Locked, so that two failures at once disable it once.
		err := row.Select(endpointColumns...).Select("owner", "failing_since").ForUpdate().First(ctx, &e)
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		at := now(ctx)
		values := db.Values{
			"status": Pending, "attempts": a.Number, "response_status": nil, "response": r.response, "error": r.err,
			"duration": int64(r.took), "attempted_at": at, "next_attempt_at": nil,
		}
		if r.status != 0 {
			values["response_status"] = r.status
		}
		replaced := e.URL != d.URL
		gone := r.status == http.StatusGone && !replaced
		last := a.Number >= maxAttempts || gone || e.DisabledAt != nil
		var wait time.Duration
		var next time.Time
		switch {
		case r.ok():
			values["status"] = Succeeded
		case last:
			values["status"] = Failed
		default:
			wait = delay(a.Number, r.retryAfter)
			next = at.Add(wait).Truncate(time.Microsecond)
			values["next_attempt_at"] = next
		}
		n, err := a.row().Update(ctx, values)
		if err != nil || n == 0 {
			return err
		}
		if wait > 0 {
			if err := job.Dispatch(ctx, deliverJob, attempt{a.Delivery, a.Number + 1, next}, wait); err != nil {
				return err
			}
		}
		if replaced {
			return nil
		}
		if r.ok() {
			if e.FailingSince != nil {
				_, err = row.Update(ctx, db.Values{"failing_since": nil})
			}
			return err
		}
		if e.FailingSince == nil {
			e.FailingSince = &at
			if _, err := row.Update(ctx, db.Values{"failing_since": at}); err != nil {
				return err
			}
		}
		var reason string
		switch {
		case e.DisabledAt != nil:
			return nil
		case gone:
			reason = "the endpoint answered 410 Gone"
		case last && at.Sub(*e.FailingSince) >= failingFor:
			reason = "every delivery has failed for " + strconv.Itoa(int(failingFor/(24*time.Hour))) + " days"
		default:
			return nil
		}
		if _, err := row.Update(ctx, db.Values{"disabled_at": at}); err != nil {
			return err
		}
		e.DisabledAt = &at
		return EndpointDisabled.Dispatch(ctx, Disabled{Owner: e.Owner, Endpoint: e.Endpoint, Reason: reason})
	}, db.Attempts(3))
}

// delay is the wait after a failed attempt, with jitter, so that the messages an outage
// stopped do not all come back at the same moment.
func delay(attempt int, atLeast time.Duration) time.Duration {
	d := waits[attempt-1]
	d += rand.N(d / 10) //nolint:gosec // G404: retry jitter, not a secret
	return max(d, atLeast)
}

// retryAfter reads the header, in seconds or a date, up to a day.
func retryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if n, err := strconv.ParseUint(header, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(n, uint64(maxRetryAfter/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(header); err == nil {
		return min(max(t.Sub(now), 0), maxRetryAfter)
	}
	return 0
}

// clean returns the start of a text from outside as valid UTF-8 on one line.
func clean(b []byte) string {
	s := strings.ToValidUTF8(string(b[:min(len(b), maxResponse)]), "")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s))
}

// Deliveries returns a page of the deliveries to an endpoint, the newest first, for the
// customer to see what happened. It fails with NotFound.
//
//	webhook.Deliveries(ctx, account.ID, in.ID, db.Page(in.Page, 50))
func Deliveries(ctx context.Context, owner, endpoint string, page db.PageRequest) (db.Paginator[Delivery], error) {
	_, ctx, err := from(ctx, owner)
	if err != nil {
		return db.Paginator[Delivery]{}, err
	}
	if _, err := find(ctx, owner, endpoint); err != nil {
		return db.Paginator[Delivery]{}, err
	}
	q := db.Table(deliveries).Join(messages, messages+".id", deliveries+".message_id").
		Where(db.Eq(deliveries+".endpoint_id", endpoint)).
		Select(messages + ".type").OrderByDesc(deliveries + ".id")
	for _, c := range []string{
		"id", "message_id", "status", "attempts", "response_status", "response", "error", "duration", "attempted_at", "next_attempt_at", "created_at",
	} {
		q = q.Select(deliveries + "." + c)
	}
	return db.Paginate[Delivery](ctx, q, page)
}

// Redeliver sends a delivery again, whatever became of it, with the same webhook-id and 10
// new attempts, which replace those that were left. While the first of them is still queued
// it does nothing, so that a customer who asks twice gets the message once, unless that
// attempt is an hour late: its job may be lost, as after queue:clear. It fails with
// NotFound, or with Refused when the endpoint is disabled: UpdateEndpoint enables it. Inside
// db.Transaction it joins the transaction.
func Redeliver(ctx context.Context, owner, id string) error {
	_, ctx, err := from(ctx, owner)
	if err != nil {
		return err
	}
	if err := joins(ctx); err != nil {
		return err
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		var e struct{ DisabledAt *time.Time }
		err := db.Table(deliveries).Join(endpoints, endpoints+".id", deliveries+".endpoint_id").
			Where(db.Eq(deliveries+".id", id), db.Eq(endpoints+".owner", owner)).
			Select(endpoints+".disabled_at").First(ctx, &e)
		if errors.Is(err, db.ErrNotFound) {
			return NotFound{}
		}
		if err != nil {
			return err
		}
		if e.DisabledAt != nil {
			return Refused{Reason: "the endpoint is disabled: save it again to enable it"}
		}
		var d struct {
			Status        Status
			Attempts      int
			NextAttemptAt *time.Time
		}
		row, at := db.Table(deliveries).Where(db.Eq("id", id)), now(ctx)
		// Locked, so that two calls at once queue one job.
		err = row.Select("status", "attempts", "next_attempt_at").ForUpdate().First(ctx, &d)
		if errors.Is(err, db.ErrNotFound) {
			return NotFound{}
		}
		if err != nil {
			return err
		}
		if d.Status == Pending && d.Attempts == 0 && d.NextAttemptAt != nil && d.NextAttemptAt.After(at.Add(-redeliverAfter)) {
			return nil
		}
		if _, err := row.Update(ctx, db.Values{"status": Pending, "attempts": 0, "next_attempt_at": at}); err != nil {
			return err
		}
		return job.Dispatch(ctx, deliverJob, attempt{id, 1, at}, 0)
	})
}

// Prune deletes the messages sent more than olderThan ago, with their deliveries, and returns
// how many messages there were. It keeps those that still wait for an attempt, unless it is a
// week late: its job is lost, as after queue:clear. The command webhook:prune does the same,
// with --older=720h, 30 days, by default.
func Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan < 0 {
		return 0, errors.New("webhook: Prune needs a duration of zero or more")
	}
	at := now(ctx)
	return db.Table(messages).Where(
		db.LT("created_at", at.Add(-olderThan)),
		db.NotExistsQuery(db.Table(deliveries).Where(
			db.Eq("message_id", db.Col(messages+".id")), db.Eq("status", Pending),
			db.GTE("next_attempt_at", at.Add(-lostAfter)),
		)),
	).Delete(db.Connection(ctx, ""))
}

type (
	pruneInput struct {
		// Older keeps what was sent less than this ago.
		Older time.Duration `json:"older,omitzero" validate:"omitempty,min=1ms"`
	}
	pruneOutput struct {
		Deleted int64 `json:"deleted"`
	}
)

func prune(ctx context.Context, in pruneInput) (pruneOutput, core.NoErrors) {
	n, err := Prune(ctx, cmp.Or(in.Older, 30*24*time.Hour))
	return pruneOutput{n}, err
}

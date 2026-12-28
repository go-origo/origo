package queuetest

import (
	"bytes"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/queue"
)

// long is a lease or a delay that never ends during a test, short one it waits for.
const (
	long  = time.Hour
	short = 200 * time.Millisecond
	// margin is how far the clock of the store may be behind that of the test.
	margin = 300 * time.Millisecond
)

// Run checks that a queue.Store keeps the contract the worker relies on. open returns an
// empty store, once for each subtest; one on a shared server uses a prefix of its own:
//
//	func TestStore(t *testing.T) {
//		queuetest.Run(t, func(t *testing.T) queue.Store { return newStore(t, rand.Text()) })
//	}
func Run(t *testing.T, open func(t *testing.T) queue.Store) {
	t.Helper()
	for _, test := range []struct {
		name string
		run  func(s store)
	}{
		{"Order", order},
		{"Payload", payloads},
		{"Delay", delays},
		{"OneWinner", oneWinner},
		{"Lease", leases},
		{"Snooze", snoozes},
		{"SettleTwice", settleTwice},
		{"Next", next},
		{"Unique", unique},
		{"UniqueUntil", uniqueUntil},
		{"Debounce", debounce},
		{"Failed", failed},
		{"PauseAndClear", pauseAndClear},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(store{t, open(t)}) })
	}
}

// store is a queue.Store whose errors end the test.
type store struct {
	t *testing.T
	s queue.Store
}

func (s store) must(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

// record is a job of the queue "a" that is due.
func record(name string, change ...func(*queue.Record)) queue.Record {
	r := queue.Record{Job: name, Queue: "a", Payload: []byte(name), Priority: 1, Max: 3}
	for _, f := range change {
		f(&r)
	}
	return r
}

func (s store) push(jobs ...queue.Record) {
	s.t.Helper()
	s.must(s.s.Push(s.t.Context(), jobs))
}

func (s store) reserve(limit int, lease time.Duration) []queue.Reserved {
	s.t.Helper()
	jobs, err := s.s.Reserve(s.t.Context(), "a", limit, lease)
	s.must(err)
	return jobs
}

// one reserves the only job there is.
func (s store) one() queue.Reserved {
	s.t.Helper()
	jobs := s.reserve(10, long)
	if len(jobs) != 1 {
		s.t.Fatalf("reserved %+v, want one job", jobs)
	}
	return jobs[0]
}

func (s store) settle(job queue.Reserved, end queue.End, want bool) {
	s.t.Helper()
	held, err := s.s.Settle(s.t.Context(), job, end)
	s.must(err)
	if held != want {
		s.t.Fatalf("Settle(%s, %s) = %v, want %v", job.Job, end.Outcome, held, want)
	}
}

func (s store) end(job queue.Reserved, o queue.Outcome) {
	s.t.Helper()
	s.settle(job, queue.End{Outcome: o, Error: "broken"}, true)
}

// want fails unless exactly the named jobs are due, in this order, and reserves them.
func (s store) want(names ...string) []queue.Reserved {
	s.t.Helper()
	jobs := s.reserve(100, long)
	got := []string{}
	for _, j := range jobs {
		got = append(got, j.Job)
	}
	if !slices.Equal(got, append([]string{}, names...)) {
		s.t.Fatalf("reserved %q, want %q", got, names)
	}
	return jobs
}

func (s store) size(want queue.Size) {
	s.t.Helper()
	sizes, err := s.s.Sizes(s.t.Context())
	s.must(err)
	i := slices.IndexFunc(sizes, func(z queue.Size) bool { return z.Queue == want.Queue })
	if i < 0 || sizes[i] != want {
		s.t.Fatalf("Sizes = %+v, want %+v", sizes, want)
	}
}

func order(s store) {
	priority := func(n int) func(*queue.Record) { return func(r *queue.Record) { r.Priority = n } }
	other := record("other")
	other.Queue = "b"
	s.push(record("4", priority(4)), record("2a", priority(2)), record("2b", priority(2)), other)
	s.push(record("1"))
	s.size(queue.Size{Queue: "a", Waiting: 4})
	var got []string
	for _, limit := range []int{1, 2, 5} {
		for _, j := range s.reserve(limit, long) {
			got = append(got, j.Job)
		}
	}
	if !slices.Equal(got, []string{"1", "2a", "2b", "4"}) {
		s.t.Errorf("reserved %q", got)
	}
	s.size(queue.Size{Queue: "a", Running: 4})
	s.size(queue.Size{Queue: "b", Waiting: 1})
	s.want()
}

func payloads(s store) {
	binary := append([]byte("\x00\xff{\"a\":\"\u00e8\"}\r\n"), bytes.Repeat([]byte{0, 255}, 1<<16)...)
	s.push(record("binary", func(r *queue.Record) { r.Payload, r.Max = binary, 32767 }))
	j := s.one()
	if j.ID <= 0 || j.Job != "binary" || j.Queue != "a" || j.Attempt != 1 || j.Max != 32767 || !bytes.Equal(j.Payload, binary) {
		s.t.Errorf("reserved %d %s of %s, attempt %d of %d, and %d bytes", j.ID, j.Job, j.Queue, j.Attempt, j.Max, len(j.Payload))
	}
	s.push() // no job
	many := make([]queue.Record, 3000)
	for i := range many {
		many[i] = record(strconv.Itoa(i))
	}
	s.push(many...)
	if jobs := s.reserve(len(many), long); len(jobs) != len(many) || jobs[2999].Job != "2999" {
		s.t.Errorf("reserved %d jobs", len(jobs))
	}
}

func delays(s store) {
	at := func(d time.Duration) func(*queue.Record) {
		return func(r *queue.Record) { r.At = time.Now().Add(d) }
	}
	s.push(record("later", at(long)), record("soon", at(short)), record("past", at(-long)))
	s.size(queue.Size{Queue: "a", Waiting: 1, Delayed: 2})
	s.want("past")
	time.Sleep(short + margin)
	s.size(queue.Size{Queue: "a", Waiting: 1, Delayed: 1, Running: 1})
	s.want("soon")
	s.want()
}

func oneWinner(s store) {
	const jobs, workers = 200, 50
	var records []queue.Record
	for i := range jobs {
		records = append(records, record(strconv.Itoa(i)))
	}
	s.push(records...)
	var mu sync.Mutex
	won := map[int64]int{}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				got, err := s.s.Reserve(s.t.Context(), "a", 3, long)
				if err != nil {
					s.t.Error(err)
				}
				if len(got) == 0 {
					return
				}
				mu.Lock()
				for _, j := range got {
					won[j.ID]++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(won) != jobs {
		s.t.Errorf("%d jobs were reserved, want %d", len(won), jobs)
	}
	for id, n := range won {
		if n != 1 {
			s.t.Errorf("job %d has %d workers", id, n)
		}
	}
}

func leases(s store) {
	s.push(record("dead"), record("alive"), record("new", func(r *queue.Record) { r.Priority = 2 }))
	first := s.reserve(2, short)
	if len(first) != 2 {
		s.t.Fatalf("reserved %+v", first)
	}
	if held, err := s.s.Renew(s.t.Context(), first[1], long); !held || err != nil {
		s.t.Fatalf("Renew = %v, %v", held, err)
	}
	time.Sleep(short + margin)
	s.size(queue.Size{Queue: "a", Waiting: 2, Running: 1})
	jobs := s.want("dead", "new")
	if j := jobs[0]; j.ID != first[0].ID || j.Attempt != 2 || j.Lease == first[0].Lease {
		s.t.Errorf("reserved %+v, before that %+v", j, first[0])
	}
	// The first worker is late: it must not end the attempt of the second.
	if held, err := s.s.Renew(s.t.Context(), first[0], long); held || err != nil {
		s.t.Errorf("a late Renew = %v, %v", held, err)
	}
	for _, o := range []queue.Outcome{queue.Succeeded, queue.Retrying, queue.Snoozed, queue.Failed} {
		s.settle(first[0], queue.End{Outcome: o, Next: []queue.Record{record("never")}}, false)
	}
	s.size(queue.Size{Queue: "a", Running: 3})
	s.end(jobs[0], queue.Succeeded)
	s.settle(jobs[0], queue.End{Outcome: queue.Succeeded}, false) // once
	s.end(first[1], queue.Succeeded)
	s.size(queue.Size{Queue: "a", Running: 1})
}

func snoozes(s store) {
	s.push(record("job"))
	first := s.one()
	s.end(first, queue.Snoozed)
	second := s.one()
	if second.Attempt != 1 || second.Lease == first.Lease {
		s.t.Errorf("after a snooze %+v, before %+v", second, first)
	}
	// The attempt has the same number, but another worker.
	s.settle(first, queue.End{Outcome: queue.Succeeded}, false)
	s.end(second, queue.Retrying)
	third := s.one()
	if third.Attempt != 2 {
		s.t.Errorf("after a retry %+v", third)
	}
	s.settle(third, queue.End{Outcome: queue.Retrying, At: time.Now().Add(short), Error: "broken"}, true)
	s.size(queue.Size{Queue: "a", Delayed: 1})
	s.want()
	time.Sleep(short + margin)
	if j := s.one(); j.Attempt != 3 || string(j.Payload) != "job" {
		s.t.Errorf("after two retries %+v", j)
	}
}

// settleTwice is a worker that did not get the answer to its first call.
func settleTwice(s store) {
	for _, o := range []queue.Outcome{queue.Succeeded, queue.Snoozed, queue.Retrying, queue.Failed} {
		s.push(record(string(o)))
		job, end := s.one(), queue.End{Outcome: o, Error: "broken"}
		if o == queue.Succeeded {
			end.Next = []queue.Record{record("next", func(r *queue.Record) { r.Queue = "b" })}
		} else {
			end.At = time.Now().Add(long)
		}
		s.settle(job, end, true)
		s.settle(job, end, false)
	}
	s.size(queue.Size{Queue: "a", Delayed: 2, Failed: 1})
	s.size(queue.Size{Queue: "b", Waiting: 1})
}

func next(s store) {
	s.push(record("one"))
	two := record("two")
	two.Queue = "b"
	s.settle(s.one(), queue.End{Outcome: queue.Succeeded, Next: []queue.Record{
		two, record("three", func(r *queue.Record) { r.At = time.Now().Add(long) }),
	}}, true)
	s.size(queue.Size{Queue: "a", Delayed: 1})
	s.size(queue.Size{Queue: "b", Waiting: 1})
}

func unique(s store) {
	key := func(r *queue.Record) { r.UniqueKey = "k" }
	s.push(record("first", key), record("second", key), record("other", func(r *queue.Record) { r.UniqueKey = "o" }))
	jobs := s.want("first", "other")
	for _, o := range []queue.Outcome{queue.Snoozed, queue.Retrying} { // the job still holds it
		s.push(record("again", key))
		s.end(jobs[0], o)
		s.push(record("again", key))
		jobs = s.want("first")
	}
	s.end(jobs[0], queue.Succeeded)
	s.push(record("third", key))
	s.end(s.one(), queue.Failed)
	s.push(record("fourth", key))
	out, err := s.s.Retry(s.t.Context(), 0)
	s.must(err)
	if out != (queue.RetryOutput{Skipped: 1}) {
		s.t.Errorf("Retry while another job holds the key = %+v", out)
	}
	s.end(s.want("fourth")[0], queue.Succeeded)
	if out, err = s.s.Retry(s.t.Context(), 0); err != nil || out != (queue.RetryOutput{Retried: 1}) {
		s.t.Errorf("Retry = %+v, %v", out, err)
	}
	s.push(record("fifth", key))
	s.want("third")

	free := func(r *queue.Record) { r.UniqueKey = "f" }
	s.push(record("cleared", free))
	if n, err := s.s.Clear(s.t.Context(), "a"); n != 1 || err != nil {
		s.t.Errorf("Clear = %d, %v", n, err)
	}
	s.push(record("after", free))
	s.want("after")
}

func uniqueUntil(s store) {
	until := time.Now().Add(long)
	key := func(r *queue.Record) { r.UniqueKey, r.UniqueUntil = "k", until }
	s.push(record("first", key))
	s.end(s.one(), queue.Failed) // which gives it back at once
	s.push(record("second", key))
	until = time.Now().Add(2 * short)
	s.push(record("ends", func(r *queue.Record) { r.UniqueKey, r.UniqueUntil = "e", until }))
	for _, j := range s.want("second", "ends") {
		s.end(j, queue.Succeeded)
	}
	s.push(record("third", key), record("early", func(r *queue.Record) { r.UniqueKey = "e" }))
	s.want()
	time.Sleep(2*short + margin)
	s.push(record("fourth", key), record("late", func(r *queue.Record) { r.UniqueKey = "e" }))
	s.want("late")
}

func debounce(s store) {
	wait := func(key string, d, limit time.Duration) func(*queue.Record) {
		return func(r *queue.Record) {
			if r.DebounceKey, r.DebounceLimit = key, limit; d > 0 {
				r.At = time.Now().Add(d)
			}
		}
	}
	s.push(record("a1", wait("a", 0, 0)), record("a2", wait("a", short, 0)))
	s.push(record("b1", wait("b", long, short)))
	s.push(record("b2", wait("b", long, short))) // no later than short after b1
	s.size(queue.Size{Queue: "a", Delayed: 2})
	s.want()
	time.Sleep(short + margin)
	jobs := s.want("a2", "b2")
	s.push(record("a3", wait("a", 0, 0))) // the one before it runs already
	s.end(jobs[0], queue.Succeeded)
	s.end(s.one(), queue.Succeeded)
}

func failed(s store) {
	ctx := s.t.Context()
	s.push(record("old"), record("new"), record("last"))
	jobs := s.want("old", "new", "last")
	s.settle(jobs[0], queue.End{Outcome: queue.Failed, Error: "smtp is down"}, true)
	time.Sleep(short)
	s.end(jobs[1], queue.Failed)
	s.end(jobs[2], queue.Snoozed)
	s.end(s.one(), queue.Retrying)
	s.end(s.one(), queue.Retrying)
	last := s.one()
	time.Sleep(10 * time.Millisecond)
	s.end(last, queue.Failed) // attempt 3 of 3
	s.size(queue.Size{Queue: "a", Failed: 3})

	list, err := s.s.Failed(ctx, 10)
	s.must(err)
	if len(list) != 3 || list[0].Job != "last" || list[1].Job != "new" {
		s.t.Fatalf("Failed = %+v", list)
	}
	f := list[2]
	if f.ID != jobs[0].ID || f.Job != "old" || f.Queue != "a" || f.Attempts != 1 || f.Error != "smtp is down" || time.Since(f.FailedAt).Abs() > time.Minute {
		s.t.Errorf("Failed = %+v", f)
	}
	if list, err = s.s.Failed(ctx, 1); err != nil || len(list) != 1 || list[0].Job != "last" {
		s.t.Errorf("Failed(1) = %+v, %v", list, err)
	}

	for _, id := range []int64{jobs[0].ID, jobs[2].ID} {
		if out, err := s.s.Retry(ctx, id); err != nil || out != (queue.RetryOutput{Retried: 1}) {
			s.t.Errorf("Retry = %+v, %v", out, err)
		}
		if out, err := s.s.Retry(ctx, id); err != nil || out != (queue.RetryOutput{}) {
			s.t.Errorf("Retry of a waiting job = %+v, %v", out, err)
		}
	}
	again := s.want("old", "last")
	if j := again[0]; j.Attempt != 2 || j.Max != 3 || string(j.Payload) != "old" {
		s.t.Errorf("a retried job is %+v", j)
	}
	if j := again[1]; j.Attempt != 4 || j.Max != 4 {
		s.t.Errorf("a retried job without attempts left is %+v", j)
	}
	s.end(again[0], queue.Succeeded)

	s.end(again[1], queue.Failed)
	if n, err := s.s.Flush(ctx, long); n != 0 || err != nil {
		s.t.Errorf("Flush of old jobs = %d, %v", n, err)
	}
	for _, want := range []bool{true, false} {
		if found, err := s.s.Forget(ctx, jobs[1].ID); found != want || err != nil {
			s.t.Errorf("Forget = %v, %v, want %v", found, err, want)
		}
	}
	if n, err := s.s.Flush(ctx, 0); n != 1 || err != nil {
		s.t.Errorf("Flush = %d, %v", n, err)
	}
	s.size(queue.Size{Queue: "a"})
}

func pauseAndClear(s store) {
	ctx := s.t.Context()
	if sizes, err := s.s.Sizes(ctx); len(sizes) != 0 || err != nil {
		s.t.Errorf("Sizes of an empty store = %+v, %v", sizes, err)
	}
	s.want()
	s.size(queue.Size{Queue: "a"}) // worked, without a job
	s.push(record("running"))
	job := s.one()
	s.must(s.s.Pause(ctx, "a", true))
	s.push(record("waiting"), record("later", func(r *queue.Record) { r.At = time.Now().Add(long) }))
	s.want()
	s.size(queue.Size{Queue: "a", Waiting: 1, Delayed: 1, Running: 1, Paused: true})
	s.end(job, queue.Succeeded)
	s.must(s.s.Pause(ctx, "a", false))
	running := s.want("waiting")[0]
	s.push(record("waiting"))
	if n, err := s.s.Clear(ctx, "a"); n != 2 || err != nil {
		s.t.Errorf("Clear = %d, %v", n, err)
	}
	s.size(queue.Size{Queue: "a", Running: 1})
	s.end(running, queue.Succeeded)

	s.push(record("lost"))
	lost := s.reserve(1, 1)[0]
	time.Sleep(10 * time.Millisecond)
	if n, err := s.s.Clear(ctx, "a"); n != 1 || err != nil {
		s.t.Errorf("Clear of a job whose lease ended = %d, %v", n, err)
	}
	s.settle(lost, queue.End{Outcome: queue.Retrying}, false)
	s.size(queue.Size{Queue: "a"})
}

package smstest_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/smstest"
)

func TestContract(t *testing.T) { smstest.Run(t, &smstest.Fake{}) }

// recorder keeps the failure of an assertion, which ends its goroutine.
type recorder struct {
	testing.TB
	failure string
}

func (r *recorder) Helper() {}
func (r *recorder) Fatalf(format string, args ...any) {
	r.failure = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func failure(t *testing.T, assert func(testing.TB)) string {
	r := &recorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert(r)
	}()
	<-done
	return r.failure
}

func TestAssertions(t *testing.T) {
	f := &smstest.Fake{}
	if err := f.Send(t.Context(), sms.Message{To: "+15555550123", Text: "sent"}); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordQueued(t.Context(), sms.Queued{Message: sms.Message{To: "+15555550124", Text: "queued"}}, 0); err != nil {
		t.Fatal(err)
	}
	no := func(sms.Message) bool { return false }
	for name, tt := range map[string]struct {
		assert func(testing.TB)
		want   string
	}{
		"sent":            {func(t testing.TB) { smstest.AssertSent(t, f, "+15555550123") }, ""},
		"queued":          {func(t testing.TB) { smstest.AssertQueued(t, f, "+15555550124") }, ""},
		"counts":          {func(t testing.TB) { smstest.AssertSentCount(t, f, 1); smstest.AssertQueuedCount(t, f, 1) }, ""},
		"not matching":    {func(t testing.TB) { smstest.AssertSent(t, f, "+15555550123", no) }, `sent to +15555550123: "sent"`},
		"another number":  {func(t testing.TB) { smstest.AssertQueued(t, f, "+15555550125") }, `queued to +15555550124: "queued"`},
		"queued not sent": {func(t testing.TB) { smstest.AssertSent(t, f, "+15555550124") }, "use AssertQueued"},
		"sent not queued": {func(t testing.TB) { smstest.AssertQueued(t, f, "+15555550123") }, "use AssertSent"},
		"count":           {func(t testing.TB) { smstest.AssertSentCount(t, f, 2) }, "sent 1 messages, want 2"},
		"nothing":         {func(t testing.TB) { smstest.AssertNothingSent(t, f) }, "sent 1 messages, want 0"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := failure(t, tt.assert); (got == "") != (tt.want == "") || !strings.Contains(got, tt.want) {
				t.Errorf("failure = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFailNext(t *testing.T) {
	f := &smstest.Fake{}
	down := errors.New("down")
	f.FailNext(down)
	if err := f.Send(t.Context(), sms.Message{}); !errors.Is(err, down) {
		t.Errorf("Send = %v", err)
	}
	if err := f.Send(t.Context(), sms.Message{}); err != nil || len(f.Messages()) != 1 {
		t.Errorf("second Send = %v, recorded %d", err, len(f.Messages()))
	}
}

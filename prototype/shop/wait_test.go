package shop

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu"
)

// A reader that is cancelled while another one computes the value still gets the value.
func TestCancelledWaiter(t *testing.T) {
	started := make(chan int)
	release := make(chan int)
	v := gowuwu.NewValue(func(*gowuwu.Call) (string, error) { close(started); <-release; return "it", nil })
	run(t, func(c *gowuwu.Ctx[none]) (string, error) {
		done := make(chan string)
		go func() { s, _ := v.Get(c); done <- s }()
		<-started
		ctx, cancel := context.WithCancel(c)
		cancel()
		time.AfterFunc(20*time.Millisecond, func() { close(release) })
		second, _ := v.Get(ctx)
		first := <-done
		t.Logf("first %q, cancelled reader %q", first, second)
		if second != "it" {
			t.Error("the cancelled reader got nothing")
		}
		return "", nil
	})
}

func TestPanicLogged(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	v := gowuwu.NewValue(func(*gowuwu.Call) (string, error) { panic("boom") })
	code, _ := run(t, func(c *gowuwu.Ctx[none]) (string, error) { s, _ := v.Get(c); return s, nil })
	t.Log(code, strings.Contains(log.String(), "boom"))
	if !strings.Contains(log.String(), "boom") {
		t.Error("silent")
	}
}

// Values whose functions use the command's c instead of their own argument.
func TestOuterCycle(t *testing.T) {
	if os.Getenv("OUTER") == "" {
		t.Skip()
	}
	done := make(chan int)
	go func() {
		run(t, func(c *gowuwu.Ctx[none]) (string, error) {
			var a, b *gowuwu.Value[int]
			a = gowuwu.NewValue(func(*gowuwu.Call) (int, error) { return b.Get(c) })
			b = gowuwu.NewValue(func(*gowuwu.Call) (int, error) { return a.Get(c) })
			_, err := a.Get(c)
			return "", err
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("hangs")
	}
}

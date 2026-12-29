package webhook

import (
	"bytes"
	"context"
	"encoding/base64"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/job"
)

// fakeQueue is a channel that calls itself the queue, which this module does not import.
type fakeQueue struct{ job *core.Info }

func (*fakeQueue) Name() string { return "queue" }
func (q *fakeQueue) Attach(_ channel.Key, b *core.Built) error {
	q.job = b.Commands[len(b.Commands)-1]
	return nil
}

func options(vars map[string]string, channels ...core.Channel) origo.Options[core.App] {
	return origo.Options[core.App]{Env: origo.NewEnv(vars), Config: origo.Config{Channels: append(channels, cli.New(cli.Config{}))}}
}

func TestSetup(t *testing.T) {
	bind := job.Bind
	defer func() { job.Bind = bind }()
	var bound job.Options
	job.Bind = func(app *core.App, name string, o job.Options) (*core.App, error) {
		if !app.HasChannel(channel.Key{}, "queue") {
			return nil, nil
		}
		bound = o
		return app.Connect(channel.Key{}, "queue", name), nil
	}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, tt := range []struct {
		vars  map[string]string
		queue bool
		want  []string
	}{
		{nil, false, []string{"HASH_KEY is not set", "queue.New()"}},
		{nil, true, []string{"HASH_KEY is not set", "openssl rand -base64 32"}},
		{map[string]string{"HASH_KEY": key}, false, []string{"queue.New()"}},
		{map[string]string{"HASH_KEY": key, "WEBHOOK_TIMEOUT": "31s"}, true, []string{"WEBHOOK_TIMEOUT"}},
		{map[string]string{"HASH_KEY": key, "WEBHOOK_TIMEOUT": "0s"}, true, []string{"WEBHOOK_TIMEOUT"}},
		{map[string]string{"HASH_KEY": key, "WEBHOOK_MAX_ENDPOINTS": "0"}, true, []string{"WEBHOOK_MAX_ENDPOINTS"}},
		{map[string]string{"HASH_KEY": key, "WEBHOOK_QUEUE": "hooks"}, true, nil},
	} {
		q := &fakeQueue{}
		var channels []core.Channel
		if tt.queue {
			channels = append(channels, q)
		}
		_, err := origo.New(options(tt.vars, channels...))
		if (err == nil) != (len(tt.want) == 0) {
			t.Errorf("New with %v = %v", tt.vars, err)
			continue
		}
		for _, want := range tt.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("New with %v = %v, want %q", tt.vars, err, want)
			}
		}
		if err == nil && (q.job.Address("queue") != "webhook.deliver" || bound.Queue != "hooks") {
			t.Errorf("job %v with %+v", q.job, bound)
		}
	}
}

// The queue channel of a release that does not know the jobs of modules.
func TestSetupNeedsANewQueue(t *testing.T) {
	o := options(map[string]string{"HASH_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32))}, &fakeQueue{})
	if _, err := origo.New(o); err == nil || !strings.Contains(err.Error(), "origo/queue is too old") {
		t.Errorf("New = %v", err)
	}
}

func TestDeployWarnings(t *testing.T) {
	bind := job.Bind
	defer func() { job.Bind = bind }()
	job.Bind = func(app *core.App, name string, _ job.Options) (*core.App, error) {
		return app.Connect(channel.Key{}, "queue", name), nil
	}
	for _, tt := range []struct {
		allow, queue string
		want         []string
	}{
		{"true", "hooks", []string{"WEBHOOK_ALLOW_PRIVATE"}},
		{"false", "hooks", nil},
		{"false", "", []string{"WEBHOOK_QUEUE"}},
		{"true", "default", []string{"WEBHOOK_ALLOW_PRIVATE", "WEBHOOK_QUEUE"}},
	} {
		vars := map[string]string{"WEBHOOK_ALLOW_PRIVATE": tt.allow, "HASH_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32))}
		if tt.queue != "" {
			vars["WEBHOOK_QUEUE"] = tt.queue
		}
		var out bytes.Buffer
		if ok, _ := origo.Builtin(options(vars, &fakeQueue{}), []string{"deploy:check"}, &out, &out); !ok {
			t.Errorf("deploy:check with %+v fails: %s", tt, &out)
		}
		for _, name := range []string{"WEBHOOK_ALLOW_PRIVATE", "WEBHOOK_QUEUE"} {
			if strings.Contains(out.String(), name) != slices.Contains(tt.want, name) {
				t.Errorf("deploy:check with %+v = %s", tt, &out)
			}
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for header, want := range map[string]time.Duration{
		"": 0, "120": 2 * time.Minute, " 5 ": 5 * time.Second, "0": 0, "-5": 0, "soon": 0, "1.5": 0,
		"86401": 24 * time.Hour, strconv.FormatUint(math.MaxUint64, 10): 24 * time.Hour, "99999999999999999999999": 24 * time.Hour,
		now.Add(time.Hour).Format(http.TimeFormat): time.Hour, now.Add(-time.Hour).Format(http.TimeFormat): 0,
		now.Add(48 * time.Hour).Format(http.TimeFormat): 24 * time.Hour,
	} {
		if got := retryAfter(header, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", header, got, want)
		}
	}
}

func FuzzRetryAfter(f *testing.F) {
	f.Add("120")
	f.Add("Tue, 01 Jan 2030 00:00:00 GMT")
	f.Fuzz(func(t *testing.T, header string) {
		if d := retryAfter(header, time.Now()); d < 0 || d > maxRetryAfter {
			t.Fatalf("retryAfter(%q) = %v", header, d)
		}
	})
}

func TestValidEvent(t *testing.T) {
	for name, want := range map[string]bool{
		"order.paid": true, "ping": true, "order.item_v2.Added": true,
		"": false, ".": false, "order.": false, "order..paid": false, "order paid": false, "order/paid": false, "ordine.è": false,
		strings.Repeat("a", 129): false,
	} {
		if validEvent(name) != want {
			t.Errorf("validEvent(%q) = %v", name, !want)
		}
	}
}

func TestOutsideAnApp(t *testing.T) {
	ctx := context.Background()
	if err := Event[int]("order.paid").Send(ctx, "team:1", 1); err == nil {
		t.Error("Send works outside an app")
	}
	if _, err := Prune(ctx, time.Hour); err == nil {
		t.Error("Prune works outside an app")
	}
}

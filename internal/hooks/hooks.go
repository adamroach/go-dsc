// Package hooks runs dscd's configured actions on panel events: programs
// (exec hooks) and HTTP POSTs (webhooks).
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/eventbus"
	"go.uber.org/zap"
)

// Payload is the JSON an exec hook reads on stdin and a webhook receives.
type Payload struct {
	Time          time.Time      `json:"time"`
	Event         string         `json:"event"` // e.g. "zone_open"
	Code          int            `json:"code"`  // e.g. 609
	Title         string         `json:"title"` // e.g. "Zone Open"
	Zone          int            `json:"zone,omitempty"`
	ZoneName      string         `json:"zone_name,omitempty"`
	Partition     int            `json:"partition,omitempty"`
	PartitionName string         `json:"partition_name,omitempty"`
	User          int            `json:"user,omitempty"`
	UserName      string         `json:"user_name,omitempty"`
	Fields        map[string]any `json:"fields"`
}

// NewPayload describes e.
func NewPayload(e eventbus.Event) Payload {
	return Payload{
		Time: e.Time, Event: e.Name(), Code: int(e.Code()), Title: e.Title(),
		Zone: e.Zone, ZoneName: e.ZoneName,
		Partition: e.Partition, PartitionName: e.PartitionName,
		User: e.User, UserName: e.UserName,
		Fields: e.Fields(),
	}
}

// Env returns the payload as environment variables: DSC_EVENT, DSC_CODE,
// DSC_TITLE, DSC_TIME, DSC_ZONE, DSC_ZONE_NAME, ..., and DSC_FIELD_<NAME>
// for each message field.
func (p Payload) Env() []string {
	env := []string{
		"DSC_EVENT=" + p.Event,
		"DSC_CODE=" + strconv.Itoa(p.Code),
		"DSC_TITLE=" + p.Title,
		"DSC_TIME=" + p.Time.Format(time.RFC3339),
	}
	add := func(k string, n int, name string) {
		if n != 0 {
			env = append(env, "DSC_"+k+"="+strconv.Itoa(n), "DSC_"+k+"_NAME="+name)
		}
	}
	add("ZONE", p.Zone, p.ZoneName)
	add("PARTITION", p.Partition, p.PartitionName)
	add("USER", p.User, p.UserName)
	for k, v := range p.Fields {
		env = append(env, "DSC_FIELD_"+strings.ToUpper(eventbus.SnakeCase(k))+"="+fmt.Sprint(v))
	}
	slices.Sort(env)
	return env
}

// Runner runs hooks for events from a subscription.
type Runner struct {
	log    *zap.Logger
	hooks  atomic.Pointer[config.Hooks]
	sem    chan struct{}
	client *http.Client
	// retryDelay is the first delay between webhook attempts; it doubles.
	retryDelay time.Duration
}

// New returns a Runner for cfg. cfg.MaxConcurrent fixes how many hooks run
// at once for the Runner's lifetime.
func New(cfg config.Hooks, log *zap.Logger) *Runner {
	r := &Runner{
		log:        log,
		sem:        make(chan struct{}, max(cfg.MaxConcurrent, 1)),
		client:     &http.Client{},
		retryDelay: time.Second,
	}
	r.SetConfig(cfg)
	return r
}

// SetConfig replaces the hooks, e.g. after a config reload. Hooks already
// running finish.
func (r *Runner) SetConfig(cfg config.Hooks) { r.hooks.Store(&cfg) }

// Run runs hooks for each event from sub until ctx is done or sub closes,
// then waits for running hooks, which ctx cancels.
func (r *Runner) Run(ctx context.Context, sub *eventbus.Subscription) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		var e eventbus.Event
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-sub.C:
			if !ok {
				return nil
			}
			e = ev
		}
		if e.Message == nil && e.LeftOpen == nil {
			continue
		}
		hooks := r.hooks.Load()
		var execs []config.ExecHook
		var posts []config.Webhook
		for _, h := range hooks.Exec {
			if matches(h.Filter, e) {
				execs = append(execs, h)
			}
		}
		for _, w := range hooks.Webhooks {
			if matches(w.Filter, e) {
				posts = append(posts, w)
			}
		}
		if len(execs)+len(posts) == 0 {
			continue
		}
		payload, err := json.Marshal(NewPayload(e))
		if err != nil {
			r.log.Error("encoding event", zap.Error(err))
			continue
		}
		for _, h := range execs {
			r.start(ctx, &wg, func(ctx context.Context) { r.exec(ctx, h, e, payload) })
		}
		for _, w := range posts {
			r.start(ctx, &wg, func(ctx context.Context) { r.post(ctx, w, e, payload) })
		}
	}
}

// start runs f once a slot is free. Waiting for a slot holds up later
// events, which the bus buffers.
func (r *Runner) start(ctx context.Context, wg *sync.WaitGroup, f func(context.Context)) {
	select {
	case <-ctx.Done():
		return
	case r.sem <- struct{}{}:
	}
	wg.Go(func() {
		defer func() { <-r.sem }()
		f(ctx)
	})
}

func matches(f config.Filter, e eventbus.Event) bool {
	if l := e.LeftOpen; l != nil || f.LeftOpen() {
		// zone_left_open hooks match only the events of their own schedule.
		return l != nil && f.LeftOpen() && f.After == l.After && f.Repeat == l.Repeat && f.ZoneOK(e.Zone)
	}
	if e.Report && !f.StatusReports {
		return false
	}
	if codes := f.Codes(); len(codes) > 0 && !slices.Contains(codes, e.Code()) {
		return false
	}
	if !f.ZoneOK(e.Zone) {
		return false
	}
	if len(f.Partitions) > 0 && !slices.Contains(f.Partitions, e.Partition) {
		return false
	}
	return true
}

// limitedBuffer keeps the first n bytes written to it.
type limitedBuffer struct {
	bytes.Buffer
	n int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.n - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (r *Runner) exec(ctx context.Context, h config.ExecHook, e eventbus.Event, payload []byte) {
	ctx, cancel := context.WithTimeout(ctx, h.Timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, h.Command[0], h.Command[1:]...)
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = append(os.Environ(), NewPayload(e).Env()...)
	out := &limitedBuffer{n: 4096}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = time.Second // don't hang on pipes held by grandchildren

	start := time.Now()
	err := cmd.Run()
	log := r.log.With(zap.String("hook", h.Command[0]), zap.String("event", e.Name()),
		zap.Duration("took", time.Since(start)))
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		log.Warn("exec hook timed out", zap.Duration("timeout", h.Timeout), zap.String("output", out.String()))
	case err != nil:
		log.Warn("exec hook failed", zap.Error(err), zap.String("output", out.String()))
	default:
		log.Debug("exec hook ran", zap.String("output", out.String()))
	}
}

func (r *Runner) post(ctx context.Context, w config.Webhook, e eventbus.Event, payload []byte) {
	log := r.log.With(zap.String("url", w.URL), zap.String("event", e.Name()))
	delay := r.retryDelay
	for attempt := 0; ; attempt++ {
		err := r.postOnce(ctx, w, payload)
		if err == nil {
			log.Debug("webhook delivered", zap.Int("attempt", attempt+1))
			return
		}
		permanent := false
		if se, ok := errors.AsType[statusError](err); ok && se.code < 500 && se.code != http.StatusTooManyRequests {
			permanent = true
		}
		if permanent || attempt >= w.Retries || ctx.Err() != nil {
			log.Warn("webhook failed", zap.Error(err), zap.Int("attempts", attempt+1))
			return
		}
		log.Debug("webhook failed; retrying", zap.Error(err), zap.Duration("in", delay))
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay *= 2
	}
}

type statusError struct{ code int }

func (e statusError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

func (r *Runner) postOnce(ctx context.Context, w config.Webhook, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, w.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "dscd")
	for k, v := range w.Headers {
		req.Header.Set(k, v)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return statusError{resp.StatusCode}
	}
	return nil
}

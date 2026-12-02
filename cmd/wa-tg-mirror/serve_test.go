package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/vsem-azamat/wa-tg-mirror/internal/wa"
)

// fakeConnect returns the given results one per call and counts the calls.
type fakeConnect struct {
	results []error
	calls   int
}

func (f *fakeConnect) connect(context.Context) error {
	f.calls++
	if len(f.results) == 0 {
		return nil
	}
	err := f.results[0]
	f.results = f.results[1:]
	return err
}

// fakeSleep records the pauses without waiting.
type fakeSleep struct{ pauses []time.Duration }

func (f *fakeSleep) sleep(ctx context.Context, d time.Duration) error {
	f.pauses = append(f.pauses, d)
	return ctx.Err()
}

var discardLog = slog.New(slog.DiscardHandler)

func TestConnectUntilLinkedRenewsExpiredQRSeriesWithoutPause(t *testing.T) {
	c := &fakeConnect{results: []error{wa.ErrPairingTimeout, wa.ErrPairingTimeout, wa.ErrPairingTimeout, nil}}
	s := &fakeSleep{}
	if err := connectUntilLinked(t.Context(), discardLog, c.connect, s.sleep); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if c.calls != 4 {
		t.Errorf("calls = %d, want 4", c.calls)
	}
	if len(s.pauses) != 0 {
		t.Errorf("pauses = %v, want none", s.pauses)
	}
}

func TestConnectUntilLinkedBacksOffOnFailuresAndResetsAfterTimeout(t *testing.T) {
	failed := errors.New("dial: no network")
	c := &fakeConnect{results: []error{failed, failed, failed, wa.ErrPairingTimeout, failed, nil}}
	s := &fakeSleep{}
	if err := connectUntilLinked(t.Context(), discardLog, c.connect, s.sleep); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	want := []time.Duration{firstConnectPause, 2 * firstConnectPause, 4 * firstConnectPause, firstConnectPause}
	if !slices.Equal(s.pauses, want) {
		t.Errorf("pauses = %v, want %v", s.pauses, want)
	}
}

func TestConnectUntilLinkedCapsThePause(t *testing.T) {
	failed := errors.New("dial: no network")
	results := make([]error, 20)
	for i := range results {
		results[i] = failed
	}
	c := &fakeConnect{results: results}
	s := &fakeSleep{}
	if err := connectUntilLinked(t.Context(), discardLog, c.connect, s.sleep); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if got := slices.Max(s.pauses); got != longestConnectPause {
		t.Errorf("longest pause = %v, want %v", got, longestConnectPause)
	}
}

func TestConnectUntilLinkedGivesUpOnOutdatedClient(t *testing.T) {
	c := &fakeConnect{results: []error{wa.ErrClientOutdated, nil}}
	err := connectUntilLinked(t.Context(), discardLog, c.connect, (&fakeSleep{}).sleep)
	if !errors.Is(err, wa.ErrClientOutdated) {
		t.Fatalf("err = %v, want ErrClientOutdated", err)
	}
	if c.calls != 1 {
		t.Errorf("calls = %d, want 1", c.calls)
	}
}

func TestConnectUntilLinkedStopsWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := &fakeConnect{}
	connect := func(ctx context.Context) error {
		c.calls++
		cancel()
		return ctx.Err()
	}
	err := connectUntilLinked(ctx, discardLog, connect, (&fakeSleep{}).sleep)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if c.calls != 1 {
		t.Errorf("calls = %d, want 1", c.calls)
	}
}

func TestConnectUntilLinkedStopsWhenCancelledDuringPause(t *testing.T) {
	c := &fakeConnect{results: []error{errors.New("dial: no network"), nil}}
	ctx, cancel := context.WithCancel(t.Context())
	sleep := func(ctx context.Context, d time.Duration) error {
		cancel()
		return sleepCtx(ctx, d)
	}
	err := connectUntilLinked(ctx, discardLog, c.connect, sleep)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if c.calls != 1 {
		t.Errorf("calls = %d, want 1", c.calls)
	}
}

func TestConnectUntilLinkedBacksOffOnDroppedPairing(t *testing.T) {
	c := &fakeConnect{results: []error{wa.ErrPairingDropped, wa.ErrPairingDropped, nil}}
	s := &fakeSleep{}
	if err := connectUntilLinked(t.Context(), discardLog, c.connect, s.sleep); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	want := []time.Duration{firstConnectPause, 2 * firstConnectPause}
	if !slices.Equal(s.pauses, want) {
		t.Errorf("pauses = %v, want %v", s.pauses, want)
	}
}

func TestConnectUntilLinkedGivesUpOnDeletedDevice(t *testing.T) {
	c := &fakeConnect{results: []error{fmt.Errorf("connect: %w", wastore.ErrDeviceDeleted), nil}}
	err := connectUntilLinked(t.Context(), discardLog, c.connect, (&fakeSleep{}).sleep)
	if !errors.Is(err, wastore.ErrDeviceDeleted) {
		t.Fatalf("err = %v, want ErrDeviceDeleted", err)
	}
	if c.calls != 1 {
		t.Errorf("calls = %d, want 1", c.calls)
	}
}

func TestLogoutReason(t *testing.T) {
	cases := []struct {
		name string
		evt  events.LoggedOut
		want string
	}{
		{"stream error", events.LoggedOut{OnConnect: false, Reason: events.ConnectFailureLoggedOut}, "the linked device was removed (stream error 401 device_removed)"},
		{"connect failure", events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureMainDeviceGone}, "WhatsApp refused the connection (403: primary device was logged out); the account may be locked or banned"},
		{"logged out elsewhere", events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}, "WhatsApp refused the connection (401: logged out from another device)"},
	}
	for _, c := range cases {
		if got := logoutReason(&c.evt); got != c.want {
			t.Errorf("%s: logoutReason() = %q, want %q", c.name, got, c.want)
		}
	}
}

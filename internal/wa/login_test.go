package wa

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow"
)

// series feeds QR channel items, waiting each item's delay first, as whatsmeow
// does. Run inside a synctest bubble, so the waits take no real time.
func series(steps ...step) <-chan whatsmeow.QRChannelItem {
	ch := make(chan whatsmeow.QRChannelItem, 8)
	go func() {
		for _, s := range steps {
			time.Sleep(s.after)
			ch <- s.item
		}
		if len(steps) > 0 && steps[len(steps)-1].closes {
			close(ch)
		}
	}()
	return ch
}

type step struct {
	after  time.Duration
	item   whatsmeow.QRChannelItem
	closes bool
}

func code(after, lifetime time.Duration) step {
	return step{after: after, item: whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "c", Timeout: lifetime}}
}

func final(after time.Duration, item whatsmeow.QRChannelItem) step {
	return step{after: after, item: item, closes: true}
}

func await(ctx context.Context, qrs <-chan whatsmeow.QRChannelItem) (int, error) {
	shown := 0
	err := awaitPairing(ctx, qrs, func(string) { shown++ }, time.Now)
	return shown, err
}

func TestAwaitPairingSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shown, err := await(t.Context(), series(code(0, time.Minute), final(10*time.Second, whatsmeow.QRChannelSuccess)))
		if err != nil || shown != 1 {
			t.Fatalf("err = %v, shown = %d; want nil, 1", err, shown)
		}
	})
}

func TestAwaitPairingReportsAnExhaustedSeriesAsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qrs := series(code(0, time.Minute), code(time.Minute, 20*time.Second), final(20*time.Second, whatsmeow.QRChannelTimeout))
		shown, err := await(t.Context(), qrs)
		if !errors.Is(err, ErrPairingTimeout) || shown != 2 {
			t.Fatalf("err = %v, shown = %d; want ErrPairingTimeout, 2", err, shown)
		}
	})
}

func TestAwaitPairingReportsAnEarlyTimeoutAsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// whatsmeow sends the same timeout item when the login socket disconnects.
		_, err := await(t.Context(), series(code(0, time.Minute), final(time.Second, whatsmeow.QRChannelTimeout)))
		if !errors.Is(err, ErrPairingDropped) {
			t.Fatalf("err = %v, want ErrPairingDropped", err)
		}
	})
}

func TestAwaitPairingReportsATimeoutBeforeAnyCodeAsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, err := await(t.Context(), series(final(time.Second, whatsmeow.QRChannelTimeout)))
		if !errors.Is(err, ErrPairingDropped) {
			t.Fatalf("err = %v, want ErrPairingDropped", err)
		}
	})
}

func TestAwaitPairingGivesUpWhenNoCodeArrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := await(t.Context(), series())
		if !errors.Is(err, ErrPairingDropped) {
			t.Fatalf("err = %v, want ErrPairingDropped", err)
		}
		if waited := time.Since(start); waited != firstCodeWait {
			t.Errorf("waited %v, want %v", waited, firstCodeWait)
		}
	})
}

func TestAwaitPairingGivesUpWhenTheSeriesGoesSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := await(t.Context(), series(code(0, 20*time.Second)))
		if !errors.Is(err, ErrPairingDropped) {
			t.Fatalf("err = %v, want ErrPairingDropped", err)
		}
		if waited := time.Since(start); waited != 20*time.Second+codeGrace {
			t.Errorf("waited %v, want %v", waited, 20*time.Second+codeGrace)
		}
	})
}

func TestAwaitPairingStopsWhenContextIsDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := await(ctx, series(code(0, time.Minute)))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestAwaitPairingMapsOutdatedClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, err := await(t.Context(), series(final(0, whatsmeow.QRChannelClientOutdated)))
		if !errors.Is(err, ErrClientOutdated) {
			t.Fatalf("err = %v, want ErrClientOutdated", err)
		}
	})
}

func TestAwaitPairingReportsAClosedChannelAsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := make(chan whatsmeow.QRChannelItem)
		close(ch)
		_, err := await(t.Context(), ch)
		if !errors.Is(err, ErrPairingDropped) {
			t.Fatalf("err = %v, want ErrPairingDropped", err)
		}
	})
}

func TestAwaitPairingDoesNotCountASlowUploadAgainstTheCode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qrs := series(code(0, time.Minute), code(time.Minute, 20*time.Second), final(20*time.Second, whatsmeow.QRChannelTimeout))
		slow := func(string) { time.Sleep(5 * time.Second) }
		if err := awaitPairing(t.Context(), qrs, slow, time.Now); !errors.Is(err, ErrPairingTimeout) {
			t.Fatalf("err = %v, want ErrPairingTimeout", err)
		}
	})
}

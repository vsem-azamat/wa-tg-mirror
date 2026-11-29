package wa

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
)

// ErrPairingFailed means the QR pairing ended without linking the device.
var ErrPairingFailed = errors.New("whatsapp pairing failed")

// ErrPairingTimeout means the whole QR series ran out unscanned; a new series can
// be requested at once.
var ErrPairingTimeout = fmt.Errorf("%w: qr codes ran out", ErrPairingFailed)

// ErrPairingDropped means the login socket closed, or went silent, before the QR
// series ran out; retrying at once could loop as fast as the socket drops.
var ErrPairingDropped = fmt.Errorf("%w: login connection dropped", ErrPairingFailed)

// ErrClientOutdated means WhatsApp refuses this client version; retrying cannot help.
var ErrClientOutdated = fmt.Errorf("%w: client outdated", ErrPairingFailed)

// How long to wait for WhatsApp before an attempt counts as dropped: for the first
// QR code after connecting, and past the lifetime of the code on screen (a scan
// late in its life still needs the pairing round trip).
const (
	firstCodeWait = 30 * time.Second
	codeGrace     = 15 * time.Second
)

// codeSlack absorbs timer jitter when deciding whether the last code lived out its
// lifetime before the series ended.
const codeSlack = 2 * time.Second

// Connect connects the client. A client without a session is paired first: every
// QR code of one series is passed to onQR until the phone links the device
// (nil), the series runs out (ErrPairingTimeout) or the login socket drops
// (ErrPairingDropped).
func Connect(ctx context.Context, cli *whatsmeow.Client, onQR func(code string)) error {
	if cli.Store.ID != nil {
		if err := cli.Connect(); err != nil {
			return fmt.Errorf("connect: %w", err)
		}
		return nil
	}
	qrs, err := cli.GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("qr channel: %w", err)
	}
	if err := cli.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	err = awaitPairing(ctx, qrs, onQR, time.Now)
	if err != nil {
		// whatsmeow disconnects on most outcomes itself, but not on all, and not always
		// before the channel reports: the next attempt must find the client disconnected.
		cli.Disconnect()
	}
	return err
}

// awaitPairing follows one QR series until it ends.
func awaitPairing(ctx context.Context, qrs <-chan whatsmeow.QRChannelItem, onQR func(code string), now func() time.Time) error {
	watchdog := time.NewTimer(firstCodeWait)
	defer watchdog.Stop()
	var shownAt time.Time
	var lifetime time.Duration
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-watchdog.C:
			return ErrPairingDropped
		case item, ok := <-qrs:
			if !ok {
				if err := ctx.Err(); err != nil {
					return err
				}
				return ErrPairingDropped
			}
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				// whatsmeow's clock for the code starts when it is emitted, not after the
				// owner has been shown it, which can take a slow upload.
				shownAt, lifetime = now(), item.Timeout
				onQR(item.Code)
				watchdog.Reset(item.Timeout + codeGrace)
			case whatsmeow.QRChannelSuccess.Event:
				return nil
			case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
				// Passkey pairing is not used; the QR flow continues.
			case whatsmeow.QRChannelEventError:
				return fmt.Errorf("%w: %w", ErrPairingFailed, item.Error)
			case whatsmeow.QRChannelTimeout.Event:
				// whatsmeow reports both an exhausted series and a dropped socket as a
				// timeout; only the first lets the last code live out its lifetime.
				if !shownAt.IsZero() && now().Sub(shownAt) >= lifetime-codeSlack {
					return ErrPairingTimeout
				}
				return ErrPairingDropped
			case whatsmeow.QRChannelClientOutdated.Event:
				return ErrClientOutdated
			default:
				return fmt.Errorf("%w: %s", ErrPairingFailed, item.Event)
			}
		}
	}
}

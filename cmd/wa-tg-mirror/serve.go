package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/mymmrac/telego"
	qrcode "github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/vsem-azamat/wa-tg-mirror/internal/bridge"
	"github.com/vsem-azamat/wa-tg-mirror/internal/config"
	"github.com/vsem-azamat/wa-tg-mirror/internal/store"
	"github.com/vsem-azamat/wa-tg-mirror/internal/tg"
	"github.com/vsem-azamat/wa-tg-mirror/internal/wa"
)

// handleTimeout bounds the work on one message, including media transfers and the
// waits Telegram demands when it limits the rate.
const handleTimeout = 5 * time.Minute

// closeTimeout bounds sending held albums at shutdown; Docker waits 45 s before killing.
const closeTimeout = 30 * time.Second

// heartbeatEvery is how often a connected bridge touches the heartbeat file.
const heartbeatEvery = 30 * time.Second

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", "config.yaml", "configuration file")
	heartbeat := fs.String("heartbeat", "", "file touched while WhatsApp is connected, for the health check")
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *heartbeat != "" {
		// A heartbeat left by an earlier run must not make this one look healthy.
		if err := os.Remove(*heartbeat); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove old heartbeat: %w", err)
		}
	}

	rt, err := openRuntime(ctx, log, cfg)
	if err != nil {
		return err
	}
	defer rt.close()
	cli, b, service, all, dir := rt.cli, rt.bridge, rt.service, rt.bots, rt.dir

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cli.AddEventHandler(func(evt any) {
		switch e := evt.(type) {
		case *events.Message:
			// whatsmeow delivers events one by one: a stuck request must not stall them all.
			hctx, done := context.WithTimeout(ctx, handleTimeout)
			b.HandleWhatsApp(hctx, e)
			done()
		case *events.LoggedOut:
			reason := logoutReason(e)
			log.Warn("whatsapp logged out", "reason", reason)
			service.Notify(ctx, log, cfg.OwnerID, 0, 0, "WhatsApp logged this bridge out: "+reason+". It will restart and send a new QR code.")
			cancel(errors.New("logged out of WhatsApp"))
		case *events.Connected:
			log.Info("whatsapp connected")
			go func() {
				hctx, done := context.WithTimeout(ctx, time.Minute)
				defer done()
				b.Connected(hctx)
			}()
			go b.SyncProfiles(ctx, dir)
		case *events.ChatPresence:
			// The serve context, not a per-event one: typing is repeated after the call.
			b.HandleChatPresence(ctx, e)
		case *events.GroupInfo:
			hctx, done := context.WithTimeout(ctx, handleTimeout)
			change := bridge.GroupChange{Chat: e.JID, TopicChanged: e.Topic != nil, Join: e.Join, Leave: e.Leave}
			if e.Name != nil {
				change.Name = e.Name.Name
			}
			b.HandleGroupInfo(hctx, change)
			done()
		case *events.CallOffer:
			hctx, done := context.WithTimeout(ctx, handleTimeout)
			_, video := e.Data.GetOptionalChildByTag("video")
			b.HandleCall(hctx, e.CallCreator, e.GroupJID, video)
			done()
		case *events.Picture:
			go b.PictureChanged(ctx, dir, e.JID)
		case *events.Disconnected:
			log.Warn("whatsapp disconnected")
		}
	})

	qr := service.NewQRMessage(cfg.OwnerID, log)
	fresh := cli.Store.ID == nil
	err = connectUntilLinked(ctx, log, func(ctx context.Context) error {
		return wa.Connect(ctx, cli, sendQR(ctx, log, qr))
	}, sleepCtx)
	if err != nil {
		return err
	}
	defer cli.Disconnect()
	if fresh {
		qr.Remove(ctx)
		service.Notify(ctx, log, cfg.OwnerID, 0, 0, "WhatsApp linked. The bridge is running.")
	}
	log.Info("bridge running", "people", len(cfg.People), "groups", len(cfg.Groups), "overflow", cfg.Overflow != nil)

	var wg sync.WaitGroup
	for _, bot := range all {
		wg.Go(func() {
			err := bot.Listen(ctx, log, tg.Handlers{
				Message: func(ctx context.Context, m *telego.Message) {
					in := tg.ToIncoming(m)
					if in.From != cfg.OwnerID {
						return
					}
					hctx, done := context.WithTimeout(ctx, handleTimeout)
					defer done()
					if problem := b.HandleTelegram(hctx, bot, in); problem != "" {
						bot.Notify(ctx, log, in.Chat, in.Thread, in.ID, problem)
					}
				},
				Edited: func(ctx context.Context, m *telego.Message) {
					in := tg.ToIncoming(m)
					hctx, done := context.WithTimeout(ctx, handleTimeout)
					defer done()
					if problem := b.HandleTelegramEdit(hctx, bot, in); problem != "" {
						bot.Notify(ctx, log, in.Chat, in.Thread, in.ID, problem)
					}
				},
				Reaction: func(ctx context.Context, r bridge.Reaction) {
					hctx, done := context.WithTimeout(ctx, handleTimeout)
					defer done()
					b.HandleTelegramReaction(hctx, bot, r)
				},
				PollAnswer: func(ctx context.Context, a bridge.PollAnswer) {
					hctx, done := context.WithTimeout(ctx, handleTimeout)
					defer done()
					b.HandlePollAnswer(hctx, a)
				},
			})
			if err != nil {
				cancel(fmt.Errorf("bot %s: %w", bot.Username(), err))
			}
		})
	}
	if *heartbeat != "" {
		wg.Go(func() { beat(ctx, *heartbeat, cli.IsConnected) })
	}
	<-ctx.Done()
	// Albums held for their remaining parts are sent before the clients close.
	cctx, done := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	b.Close(cctx)
	done()
	wg.Wait()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}

// beat touches path while connected reports true.
func beat(ctx context.Context, path string, connected func() bool) {
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		if connected() {
			now := time.Now()
			if err := os.Chtimes(path, now, now); errors.Is(err, os.ErrNotExist) {
				_ = os.WriteFile(path, nil, 0o600)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// healthcheck exits non-zero when the heartbeat file is older than three beats.
func healthcheck(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: wa-tg-mirror healthcheck <heartbeat file>")
	}
	fi, err := os.Stat(args[0]) //nolint:gosec // the operator names the heartbeat file
	if err != nil {
		return fmt.Errorf("no heartbeat: %w", err)
	}
	if age := time.Since(fi.ModTime()); age > 3*heartbeatEvery {
		return fmt.Errorf("heartbeat is %s old", age.Round(time.Second))
	}
	return nil
}

// runtime is what serve and backfill share: the bots, the database, the WhatsApp
// client and the bridge.
type runtime struct {
	service *tg.Bot
	bots    []*tg.Bot // the service bot first, then one per person
	byPhone map[string]bridge.Telegram
	db      *sql.DB
	store   *store.Store
	cli     *whatsmeow.Client
	dir     wa.Directory
	bridge  *bridge.Bridge
	cfg     *config.Config
	log     *slog.Logger
}

func openRuntime(ctx context.Context, log *slog.Logger, cfg *config.Config) (*runtime, error) {
	rt := &runtime{byPhone: map[string]bridge.Telegram{}, cfg: cfg, log: log}
	var err error
	rt.service, err = tg.New(ctx, log, cfg.ServiceBot.Token)
	if err != nil {
		return nil, fmt.Errorf("service bot: %w", err)
	}
	rt.bots = []*tg.Bot{rt.service}
	for _, p := range cfg.People {
		bot, err := tg.New(ctx, log, p.Bot.Token)
		if err != nil {
			return nil, fmt.Errorf("bot of %s: %w", p.Name, err)
		}
		rt.byPhone[p.Phone] = bot
		rt.bots = append(rt.bots, bot)
	}
	rt.db, err = wa.OpenDB(cfg.Database)
	if err != nil {
		return nil, err
	}
	rt.store, err = store.Open(ctx, rt.db)
	if err != nil {
		rt.close()
		return nil, err
	}
	if err := rt.newClient(ctx); err != nil {
		rt.close()
		return nil, err
	}
	return rt, nil
}

// newClient loads the WhatsApp device from the database (a new one when there is
// none) and builds the bridge around it.
func (rt *runtime) newClient(ctx context.Context) error {
	cli, err := wa.NewClient(ctx, rt.db, waLog.Stdout("wa", "WARN", false))
	if err != nil {
		return err
	}
	rt.cli = cli
	rt.dir = wa.Directory{Client: cli}
	rt.bridge, err = bridge.New(rt.log, rt.cfg, cli, rt.dir, rt.store, rt.service, rt.byPhone)
	return err
}

func (rt *runtime) close() { _ = rt.db.Close() }

// sendQR returns a callback that shows each pairing QR code to the owner in msg,
// whose photo is replaced as the codes rotate.
func sendQR(ctx context.Context, log *slog.Logger, msg *tg.QRMessage) func(code string) {
	return func(code string) {
		png, err := qrcode.Encode(code, qrcode.Medium, 512)
		if err != nil {
			log.Error("encode QR", "err", err)
			return
		}
		msg.Show(ctx, png, "Scan in WhatsApp → Settings → Linked devices → Link a device. The code renews itself every 20 s.")
	}
}

// Pauses between failed connection attempts: doubled after each failure, up to the
// maximum. A QR series that runs out unscanned is not a failure and is renewed at once.
const (
	firstConnectPause   = 5 * time.Second
	longestConnectPause = 5 * time.Minute
)

// connectUntilLinked calls connect until WhatsApp is connected, so a bridge without
// a session waits for the QR scan in one process (and one Telegram message) instead
// of exiting and being restarted. It gives up only when ctx is done, WhatsApp
// rejects the client version or the device was deleted from the store.
func connectUntilLinked(ctx context.Context, log *slog.Logger, connect func(context.Context) error, sleep func(context.Context, time.Duration) error) error {
	pause := firstConnectPause
	for {
		err := connect(ctx)
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return err
		case errors.Is(err, wa.ErrClientOutdated), errors.Is(err, wastore.ErrDeviceDeleted):
			// A deleted device cannot connect again; a restart builds a fresh one.
			return err
		case errors.Is(err, wa.ErrPairingTimeout):
			log.Info("QR codes ran out unscanned; requesting new ones")
			pause = firstConnectPause
			continue
		}
		log.Warn("whatsapp connect failed; retrying", "err", err, "pause", pause)
		if err := sleep(ctx, pause); err != nil {
			return err
		}
		pause = min(pause*2, longestConnectPause)
	}
}

// sleepCtx waits for d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// logoutReason says why WhatsApp logged the bridge out. A stream error while
// connected means the linked device was removed, from the phone or by WhatsApp;
// otherwise WhatsApp refused a connection with a failure code.
func logoutReason(e *events.LoggedOut) string {
	if !e.OnConnect {
		return "the linked device was removed (stream error 401 device_removed)"
	}
	reason := fmt.Sprintf("WhatsApp refused the connection (%s)", e.Reason)
	if e.Reason == events.ConnectFailureMainDeviceGone || e.Reason == events.ConnectFailureUnknownLogout {
		// WhatsApp Web calls these codes LOCKED and BANNED.
		reason += "; the account may be locked or banned"
	}
	return reason
}

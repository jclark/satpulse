package lab

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/gpsreg"
	"github.com/jclark/satpulse/gps/lib/ubxbin"
	"github.com/jclark/satpulse/gps/scan"
)

func TestProxyReceiverDecodesTimTPAndReconnects(t *testing.T) {
	origRetry := proxyRetryInitial
	proxyRetryInitial = 10 * time.Millisecond
	t.Cleanup(func() { proxyRetryInitial = origRetry })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	// Build two UBX-TIM-TP packets: first with GPS (TAI) time base, second with UTC time base.
	// GPS week 2421, tow 0 ms => 2026-05-31T00:00:00 GPS = TAI - 19s = UTC + 18s
	// Let's use tow = 18_000 ms (GPS) => 2026-05-31T00:00:18 GPS = 2026-05-31T00:00:37 TAI = 2026-05-31T00:00:00 UTC!
	pkt1, err := ubxbin.Serialize(&ubxbin.TimTP{
		TOWMS:   18000,
		Week:    2421,
		QErr:    -5250, // -5.250 ns
		Flags:   ubxbin.TimTPTimeBaseGNSS,
		RefInfo: ubxbin.TimTPTimeRefGPS,
	})
	if err != nil {
		t.Fatalf("serialize pkt1: %v", err)
	}
	// Second packet on UTC time base: GPS week 2421, tow = 1000 ms => 2026-05-31T00:00:01 UTC
	pkt2, err := ubxbin.Serialize(&ubxbin.TimTP{
		TOWMS: 1000,
		Week:  2421,
		QErr:  3750, // +3.750 ns
		Flags: ubxbin.TimTPTimeBaseUTC,
	})
	if err != nil {
		t.Fatalf("serialize pkt2: %v", err)
	}

	gotBytesOnProxy := make(chan int, 1)
	go func() {
		// First connection sends pkt1 and stays open briefly until drained, then closes to test reconnect.
		c1, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = c1.Write(pkt1)
		// Verify proxy client never writes anything.
		go func() {
			buf := make([]byte, 16)
			n, _ := c1.Read(buf)
			if n > 0 {
				gotBytesOnProxy <- n
			}
		}()
		time.Sleep(50 * time.Millisecond)
		c1.Close()

		// Second connection sends pkt2 and stays open until test ends.
		c2, err := ln.Accept()
		if err != nil {
			return
		}
		defer c2.Close()
		_, _ = c2.Write(pkt2)
		io.Copy(io.Discard, c2)
	}()

	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chCfg := ChannelConfig{
		Name: "f9t",
		TCP:  &TCPConfig{Address: ln.Addr().String()},
	}
	r, err := openChanReceiver(ctx, lg, chCfg)
	if err != nil {
		t.Fatalf("openChanReceiver: %v", err)
	}
	if r.receiverInfo != nil || r.configProps != nil {
		t.Error("proxy receiver must not have ReceiverInfo or ConfigProps")
	}

	var wg sync.WaitGroup
	r.start(ctx, lg, &wg, nil, nil)

	wantUTC1 := time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if q, ok := r.qErr.match(wantUTC1); ok {
			if q != -5.25 {
				t.Fatalf("pkt1 qErr = %v, want -5.25", q)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for pkt1 qErr")
		}
		time.Sleep(10 * time.Millisecond)
	}

	wantUTC2 := time.Date(2026, 5, 31, 0, 0, 1, 0, time.UTC)
	deadline = time.Now().Add(5 * time.Second)
	for {
		if q, ok := r.qErr.match(wantUTC2); ok {
			if q != 3.75 {
				t.Fatalf("pkt2 qErr = %v, want 3.75", q)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for pkt2 qErr after reconnect")
		}
		time.Sleep(20 * time.Millisecond)
	}

	select {
	case n := <-gotBytesOnProxy:
		t.Errorf("read-only proxy client unexpectedly wrote %d bytes", n)
	default:
	}

	cancel()
	wg.Wait()
}

func TestReceiverSilenceWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lg := slog.New(slog.NewTextHandler(io.Discard, nil))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pktBytes, err := ubxbin.Serialize(&ubxbin.TimTP{
			TOWMS:   18000,
			Week:    2421,
			QErr:    1000,
			Flags:   ubxbin.TimTPTimeBaseGNSS,
			RefInfo: ubxbin.TimTPTimeRefGPS,
		})
		if err != nil {
			t.Fatal(err)
		}
		formats := gpsreg.CreatePacketFormats(nil)
		var ubxFmt gpsprot.PacketFormat
		for _, f := range formats {
			if f.Tag() == gpsreg.TagUBX {
				ubxFmt = f
				break
			}
		}
		r := &chanReceiver{
			chanName: "f9t",
			pktProcs: gpsreg.CreatePacketProcessors(nil),
			qErr:     newQErrStore(),
		}
		pktCh := make(chan scan.Packet, 1)
		var warnings []string
		var mu sync.Mutex
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.consumePackets(ctx, lg, r.pktProcs, pktCh, nil, func(s string) {
				mu.Lock()
				warnings = append(warnings, s)
				mu.Unlock()
			})
		}()

		pktCh <- scan.Packet{
			Format:        ubxFmt,
			Data:          string(pktBytes),
			TRead:         time.Now(),
			ChecksumValid: true,
		}
		synctest.Wait()

		// Advance past silence timeout.
		time.Sleep(receiverSilenceTimeout + time.Second)
		synctest.Wait()

		mu.Lock()
		nWarn := len(warnings)
		mu.Unlock()
		if nWarn != 1 {
			t.Errorf("warnings = %d, want 1", nWarn)
		}

		cancel()
		<-done
	})
}

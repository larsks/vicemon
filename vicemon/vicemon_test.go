package vicemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

// request is a command received by the fake server.
type request struct {
	id   uint32
	cmd  command
	body []byte
}

func reply(kind uint8, code ErrorCode, id uint32, body ...byte) []byte {
	msg := []byte{stx, apiVersion}
	msg = le.AppendUint32(msg, uint32(len(body)))
	msg = append(msg, kind, byte(code))
	msg = le.AppendUint32(msg, id)
	return append(msg, body...)
}

// connect returns a client connected to a fake server, which sends whatever
// handler returns for each command. It hangs up when handler returns nil.
func connect(t *testing.T, handler func(request) []byte) *ViceMon {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(conn, handler)
		}
	}()
	mon := New().WithMonitorAddress(ln.Addr().String()).WithTimeout(5 * time.Second)
	if err := mon.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mon.Close() })
	return mon
}

func serve(conn net.Conn, handler func(request) []byte) {
	defer conn.Close()
	for {
		hdr := make([]byte, commandHeaderSize)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return
		}
		req := request{id: le.Uint32(hdr[6:]), cmd: command(hdr[10]), body: make([]byte, le.Uint32(hdr[2:]))}
		if _, err := io.ReadFull(conn, req.body); err != nil {
			return
		}
		out := handler(req)
		if out == nil {
			return
		}
		conn.Write(out)
	}
}

func TestBuilder(t *testing.T) {
	if got := New().address; got != "localhost:6502" {
		t.Errorf("default address = %q", got)
	}
	if got := New().WithMonitorAddress("10.10.10.10:1234").address; got != "10.10.10.10:1234" {
		t.Errorf("address = %q", got)
	}
}

// The expected bytes are the example from the VICE manual.
func TestEncodeCommand(t *testing.T) {
	got := encodeCommand(0x1234dead, cmdCheckpointSet, []byte{0xe2, 0xfc, 0xe3, 0xfc, 1, 1, 4, 1})
	want := []byte{2, 2, 8, 0, 0, 0, 0xad, 0xde, 0x34, 0x12, 0x12, 0xe2, 0xfc, 0xe3, 0xfc, 1, 1, 4, 1}
	if !bytes.Equal(got, want) {
		t.Errorf("got % x, want % x", got, want)
	}
}

func TestNotConnected(t *testing.T) {
	mon := New()
	if err := mon.Ping(t.Context()); !errors.Is(err, ErrNotConnected) {
		t.Errorf("Ping: %v", err)
	}
	if _, err := mon.Subscribe(); !errors.Is(err, ErrNotConnected) {
		t.Errorf("Subscribe: %v", err)
	}
	if err := mon.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestReadMemoryRequest(t *testing.T) {
	var got []byte
	mon := connect(t, func(r request) []byte {
		got = r.body
		return reply(0x01, 0, r.id, 2, 0, 0xaa, 0xbb)
	})
	data, err := mon.ReadMemory(t.Context(), 0xfffe, 2, InBank(0x0102), InMemspace(Drive9), WithSideEffects())
	if err != nil || !bytes.Equal(data, []byte{0xaa, 0xbb}) {
		t.Fatalf("got % x, %v", data, err)
	}
	if want := []byte{1, 0xfe, 0xff, 0xff, 0xff, 2, 2, 1}; !bytes.Equal(got, want) {
		t.Errorf("request body % x, want % x", got, want)
	}
}

func TestInvalidArgumentsAreNotSent(t *testing.T) {
	mon := connect(t, func(r request) []byte {
		t.Errorf("unexpected command %v", r.cmd)
		return nil
	})
	ctx := t.Context()
	long := string(make([]byte, 256))
	for name, fn := range map[string]func() error{
		"past end":      func() error { _, err := mon.ReadMemory(ctx, 0xffff, 2); return err },
		"empty read":    func() error { _, err := mon.ReadMemory(ctx, 0, 0); return err },
		"empty write":   func() error { return mon.WriteMemory(ctx, 0, nil) },
		"reversed":      func() error { _, err := mon.SetCheckpoint(ctx, CheckpointSpec{Start: 2, End: 1}); return err },
		"empty name":    func() error { _, err := mon.GetResource(ctx, ""); return err },
		"long filename": func() error { return mon.Autostart(ctx, long, 0, true) },
		"zero byte":     func() error { return mon.KeyboardFeed(ctx, []byte("A\x00B")) },
		"no steps":      func() error { return mon.Step(ctx, 0, false) },
		"no history":    func() error { _, err := mon.CPUHistory(ctx, MainMemory, 0); return err },
	} {
		if fn() == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestCommandError(t *testing.T) {
	mon := connect(t, func(r request) []byte {
		if r.cmd == cmdPing {
			return reply(0x81, 0, r.id)
		}
		// VICE answers some invalid commands twice.
		return append(reply(0, 0x80, r.id), reply(0, 0x01, r.id)...)
	})
	_, err := mon.GetResource(t.Context(), "x")
	var ce *CommandError
	if !errors.As(err, &ce) || ce.Command != "resource get" || !errors.Is(err, ErrInvalidLength) {
		t.Errorf("got %v", err)
	}
	if err := mon.Ping(t.Context()); err != nil {
		t.Errorf("Ping after error: %v", err)
	}
}

// Responses are matched by request ID, even when they arrive out of order.
func TestConcurrentCommands(t *testing.T) {
	var held []byte
	mon := connect(t, func(r request) []byte {
		resp := reply(0x01, 0, r.id, 1, 0, r.body[1])
		if held == nil {
			held = resp
			return []byte{}
		}
		out := append(resp, held...)
		held = nil
		return out
	})
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			data, err := mon.ReadMemory(t.Context(), uint16(i), 1)
			if err != nil || data[0] != byte(i) {
				t.Errorf("read %d: % x, %v", i, data, err)
			}
		})
	}
	wg.Wait()
}

func TestTimeout(t *testing.T) {
	mon := connect(t, func(r request) []byte {
		if r.cmd == cmdPing {
			return []byte{}
		}
		return reply(uint8(r.cmd), 0, r.id)
	})
	mon.WithTimeout(20 * time.Millisecond)
	if err := mon.Ping(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
	mon.WithTimeout(5 * time.Second)
	if err := mon.Continue(t.Context()); err != nil {
		t.Errorf("command after timeout: %v", err)
	}
}

func TestConnectionLostAndReconnect(t *testing.T) {
	mon := connect(t, func(r request) []byte {
		if r.cmd == cmdQuit {
			return nil
		}
		return reply(uint8(r.cmd), 0, r.id)
	})
	if err := mon.Connect(t.Context()); !errors.Is(err, ErrAlreadyConnected) {
		t.Errorf("second Connect: %v", err)
	}
	sub, err := mon.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	if err := mon.Quit(t.Context()); !errors.Is(err, io.EOF) {
		t.Errorf("Quit: %v", err)
	}
	if _, err := sub.Next(t.Context()); !errors.Is(err, io.EOF) {
		t.Errorf("Next: %v", err)
	}
	if err := mon.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := mon.Ping(t.Context()); err != nil {
		t.Errorf("Ping after reconnect: %v", err)
	}
}

func TestCloseInterruptsCommand(t *testing.T) {
	received := make(chan struct{})
	mon := connect(t, func(request) []byte { close(received); return []byte{} })
	errc := make(chan error)
	go func() { errc <- mon.Ping(context.Background()) }()
	<-received
	mon.Close()
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Errorf("got %v", err)
	}
}

func TestGarbageEndsConnection(t *testing.T) {
	mon := connect(t, func(request) []byte { return []byte("HTTP/1.1 400 Bad Request\r\n") })
	if err := mon.Ping(t.Context()); !errors.Is(err, ErrProtocol) {
		t.Errorf("got %v", err)
	}
}

func TestEvents(t *testing.T) {
	mon := connect(t, func(r request) []byte {
		var out []byte
		out = append(out, reply(0x31, 0, eventID, 1, 0, 3, 3, 0xcf, 0xe5)...)
		out = append(out, reply(0x62, 0, eventID, 0xcf, 0xe5)...)
		out = append(out, reply(0x61, 0, eventID)...)
		out = append(out, reply(0x61, 0, eventID, 1, 2)...)
		out = append(out, reply(0x62, 0, eventID, 1)...) // Truncated.
		return append(out, reply(0x81, 0, r.id)...)
	})
	sub, err := mon.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	if err := mon.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := func() Event {
		t.Helper()
		ev, err := sub.Next(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	if ev, ok := next().(RegistersEvent); !ok || len(ev.Registers) != 1 || ev.Registers[0] != (RegisterValue{3, 0xe5cf}) {
		t.Errorf("registers event: %+v", ev)
	}
	if ev := next(); ev != (StoppedEvent{PC: 0xe5cf}) {
		t.Errorf("stopped event: %+v", ev)
	}
	if ev, ok := next().(JamEvent); !ok || ev.PC != nil {
		t.Errorf("jam event: %+v", ev)
	}
	if ev, ok := next().(JamEvent); !ok || ev.PC == nil || *ev.PC != 0x0201 {
		t.Errorf("jam event with PC: %+v", ev)
	}
	if ev, ok := next().(UnknownEvent); !ok || ev.Type != 0x62 {
		t.Errorf("truncated event: %+v", ev)
	}
	sub.Close()
	if _, err := sub.Next(t.Context()); !errors.Is(err, ErrClosed) {
		t.Errorf("Next after Close: %v", err)
	}
}

// A stop caused by the command itself must not be mistaken for the stop that
// follows it.
func TestContinueAndWaitIgnoresInitialStop(t *testing.T) {
	mon := connect(t, func(r request) []byte {
		out := reply(0x62, 0, eventID, 1, 0)
		out = append(out, reply(0xaa, 0, r.id)...)
		out = append(out, reply(0x63, 0, eventID, 1, 0)...)
		return append(out, reply(0x62, 0, eventID, 2, 0)...)
	})
	if ev, err := mon.ContinueAndWait(t.Context()); err != nil || ev.PC != 2 {
		t.Errorf("got %+v, %v", ev, err)
	}
}

// Fields added to array items by newer versions of VICE are skipped.
func TestItemsSkipUnknownFields(t *testing.T) {
	mon := connect(t, func(r request) []byte {
		return reply(0x82, 0, r.id, 2, 0,
			8, 1, 0, 3, 'r', 'a', 'm', 0xff, 0xff,
			5, 3, 0, 2, 'i', 'o')
	})
	banks, err := mon.BanksAvailable(t.Context())
	if err != nil || len(banks) != 2 || banks[0] != (Bank{1, "ram"}) || banks[1] != (Bank{3, "io"}) {
		t.Errorf("got %+v, %v", banks, err)
	}
}

func TestTruncatedResponse(t *testing.T) {
	mon := connect(t, func(r request) []byte { return reply(r.cmd.responseType(), 0, r.id, 9, 0, 3) })
	if _, err := mon.BanksAvailable(t.Context()); !errors.Is(err, ErrProtocol) {
		t.Errorf("banks: %v", err)
	}
	if _, err := mon.GetCheckpoint(t.Context(), 1); !errors.Is(err, ErrProtocol) {
		t.Errorf("checkpoint: %v", err)
	}
	if _, err := mon.GetDisplay(t.Context(), VICII); !errors.Is(err, ErrProtocol) {
		t.Errorf("display: %v", err)
	}
}

func TestKeyboardFeedSplitsLongText(t *testing.T) {
	var got []byte
	mon := connect(t, func(r request) []byte {
		if int(r.body[0]) != len(r.body)-1 {
			t.Errorf("length byte %d for %d bytes", r.body[0], len(r.body)-1)
		}
		got = append(got, r.body[1:]...)
		return reply(0x72, 0, r.id)
	})
	text := bytes.Repeat([]byte("AB"), 300)
	if err := mon.KeyboardFeed(t.Context(), text); err != nil || !bytes.Equal(got, text) {
		t.Errorf("received %d bytes, %v", len(got), err)
	}
}

func TestDoAndContinue(t *testing.T) {
	var cmds []command
	var failExit bool
	mon := connect(t, func(r request) []byte {
		cmds = append(cmds, r.cmd)
		if r.cmd == cmdExit && failExit {
			return reply(0, ErrFailed, r.id)
		}
		if r.cmd == cmdMemoryGet {
			return reply(0x01, 0, r.id, 1, 0, 0xaa)
		}
		return reply(uint8(r.cmd), 0, r.id)
	})
	expect := func(want ...command) {
		t.Helper()
		if !slices.Equal(cmds, want) {
			t.Errorf("commands %v, want %v", cmds, want)
		}
		cmds = nil
	}

	data, err := mon.ReadMemoryAndContinue(t.Context(), 0, 1)
	if err != nil || !bytes.Equal(data, []byte{0xaa}) {
		t.Errorf("read: % x, %v", data, err)
	}
	expect(cmdMemoryGet, cmdExit)

	if err := mon.WriteMemoryAndContinue(t.Context(), 0, []byte{1}); err != nil {
		t.Errorf("write: %v", err)
	}
	expect(cmdMemorySet, cmdExit)

	// Execution resumes even if fn fails and ctx has ended.
	errFn := errors.New("fn failed")
	ctx, cancel := context.WithCancel(t.Context())
	fail := func(context.Context) error { cancel(); return errFn }
	if err := mon.DoAndContinue(ctx, fail); err != errFn {
		t.Errorf("failing fn: %v", err)
	}
	expect(cmdExit)

	failExit = true
	if err := mon.DoAndContinue(ctx, fail); !errors.Is(err, errFn) || !errors.Is(err, ErrFailed) {
		t.Errorf("both failing: %v", err)
	}
	expect(cmdExit)
	data, err = mon.ReadMemoryAndContinue(t.Context(), 0, 1)
	if len(data) != 1 || !errors.Is(err, ErrFailed) {
		t.Errorf("read with failing resume: % x, %v", data, err)
	}

	mon.Close()
	if err := mon.WriteMemoryAndContinue(t.Context(), 0, []byte{1}); err != ErrNotConnected {
		t.Errorf("not connected: %v", err)
	}
}

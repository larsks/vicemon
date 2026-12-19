package vicemon

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// startVICE runs the emulator named by VICEMON_TEST_X64SC without a window or
// sound, and returns a client connected to it.
func startVICE(t *testing.T) *ViceMon {
	t.Helper()
	path := os.Getenv("VICEMON_TEST_X64SC")
	if path == "" {
		t.Skip("set VICEMON_TEST_X64SC to the path of x64sc to run this test")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	home := t.TempDir()
	var log bytes.Buffer
	cmd := exec.Command(path, "-default", "+saveres", "-sounddev", "dummy",
		"-binarymonitor", "-binarymonitoraddress", "ip4://"+addr)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+home, "XDG_STATE_HOME="+home,
		"XDG_CACHE_HOME="+home, "XDG_DATA_HOME="+home,
		"SDL_VIDEODRIVER=dummy", "SDL_AUDIODRIVER=dummy", "SDL_RENDER_DRIVER=software")
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-exited
		if t.Failed() {
			t.Logf("VICE output:\n%s", log.Bytes())
		}
	})

	mon := New().WithMonitorAddress(addr)
	for deadline := time.Now().Add(20 * time.Second); ; {
		err := mon.Connect(t.Context())
		if err == nil {
			break
		}
		select {
		case <-exited:
			t.Fatal("VICE exited")
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { mon.Close() })
	return mon
}

func TestVICE(t *testing.T) {
	mon := startVICE(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Let the machine boot to the BASIC input loop, which waits for a key.
	boot, err := mon.SetBreakpoint(ctx, 0xe5cd)
	check(t, err)
	stop, err := mon.ContinueAndWait(ctx)
	check(t, err)
	if stop.PC != 0xe5cd {
		t.Fatalf("stopped at $%04x", stop.PC)
	}
	check(t, mon.DeleteCheckpoint(ctx, boot.Number))

	t.Run("info", func(t *testing.T) {
		check(t, mon.Ping(ctx))
		info, err := mon.GetInfo(ctx)
		check(t, err)
		t.Logf("%+v", info)
		if len(info.Version) != 4 || info.Version[0] != 3 {
			t.Error("unexpected version")
		}
		banks, err := mon.BanksAvailable(ctx)
		check(t, err)
		t.Logf("%+v", banks)
		if len(banks) < 4 {
			t.Error("missing banks")
		}
	})

	t.Run("memory", func(t *testing.T) {
		want := []byte{1, 2, 3, 4}
		check(t, mon.WriteMemory(ctx, 0xc100, want))
		got, err := mon.ReadMemory(ctx, 0xc100, 4)
		check(t, err)
		if !bytes.Equal(got, want) {
			t.Errorf("got % x", got)
		}
		all, err := mon.ReadMemory(ctx, 0, 0x10000)
		check(t, err)
		if len(all) != 0x10000 || !bytes.Equal(all[0xc100:0xc104], want) {
			t.Errorf("full read returned %d bytes", len(all))
		}
		_, err = mon.ReadMemory(ctx, 0, 1, InMemspace(9))
		if !errors.Is(err, ErrInvalidMemspace) {
			t.Errorf("invalid memspace: %v", err)
		}
		_, err = mon.ReadMemory(ctx, 0, 1, InBank(999))
		if !errors.Is(err, ErrInvalidParameter) {
			t.Errorf("invalid bank: %v", err)
		}
	})

	t.Run("checkpoints", func(t *testing.T) {
		cp, err := mon.SetCheckpoint(ctx, CheckpointSpec{Start: 0x1000, End: 0x10ff, Operations: OnLoad | OnStore, Disabled: true})
		check(t, err)
		if cp.Start != 0x1000 || cp.End != 0x10ff || cp.Operations != OnLoad|OnStore || cp.Enabled || !cp.Stop {
			t.Errorf("created %+v", cp)
		}
		check(t, mon.EnableCheckpoint(ctx, cp.Number, true))
		check(t, mon.SetCondition(ctx, cp.Number, "A == $20"))
		got, err := mon.GetCheckpoint(ctx, cp.Number)
		check(t, err)
		if !got.Enabled || !got.HasCondition {
			t.Errorf("updated %+v", got)
		}
		list, err := mon.ListCheckpoints(ctx)
		check(t, err)
		if len(list) != 1 || list[0] != got {
			t.Errorf("list %+v", list)
		}
		check(t, mon.DeleteCheckpoint(ctx, cp.Number))
		if err := mon.DeleteCheckpoint(ctx, cp.Number); !errors.Is(err, ErrNotFound) {
			t.Errorf("second delete: %v", err)
		}
	})

	t.Run("execution", func(t *testing.T) {
		check(t, mon.WriteMemory(ctx, 0xc000, []byte{
			0xa9, 0x42, // c000 LDA #$42
			0x20, 0x08, 0xc0, // c002 JSR $c008
			0x4c, 0x05, 0xc0, // c005 JMP $c005
			0xa2, 0x07, // c008 LDX #$07
			0x60, // c00a RTS
		}))
		saved, err := mon.GetRegisters(ctx, MainMemory)
		check(t, err)
		// Disable interrupts, so that they do not disturb stepping.
		check(t, mon.SetRegisters(ctx, MainMemory, map[string]uint16{"pc": 0xc000, "FL": 0x24}))
		if err := mon.SetRegisters(ctx, MainMemory, map[string]uint16{"A": 0x100}); err == nil {
			t.Error("oversized register value accepted")
		}

		expect := func(pc uint16, ev StoppedEvent, err error) {
			t.Helper()
			check(t, err)
			if ev.PC != pc {
				t.Fatalf("stopped at $%04x, want $%04x", ev.PC, pc)
			}
		}
		ev, err := mon.StepAndWait(ctx, 1, false)
		expect(0xc002, ev, err)
		ev, err = mon.StepAndWait(ctx, 1, false)
		expect(0xc008, ev, err)
		ev, err = mon.ExecuteUntilReturnAndWait(ctx)
		expect(0xc005, ev, err)

		regs, err := mon.GetRegisters(ctx, MainMemory)
		check(t, err)
		if regs["A"] != 0x42 || regs["X"] != 7 || regs["PC"] != 0xc005 {
			t.Errorf("registers %v", regs)
		}

		hist, err := mon.CPUHistory(ctx, MainMemory, 4)
		check(t, err)
		t.Logf("%+v", hist)
		if len(hist) != 4 || len(hist[0].Instruction) == 0 {
			t.Error("unexpected history")
		}

		check(t, mon.SetRegisters(ctx, MainMemory, map[string]uint16{"PC": 0xc002}))
		ev, err = mon.StepAndWait(ctx, 1, true)
		expect(0xc005, ev, err)

		cp, err := mon.SetBreakpoint(ctx, 0xc00a)
		check(t, err)
		sub, err := mon.Subscribe()
		check(t, err)
		defer sub.Close()
		check(t, mon.SetRegisters(ctx, MainMemory, map[string]uint16{"PC": 0xc000}))
		ev, err = mon.ContinueAndWait(ctx)
		expect(0xc00a, ev, err)
		for hit := false; !hit; {
			ev, err := sub.Next(ctx)
			check(t, err)
			if c, ok := ev.(CheckpointEvent); ok {
				hit = true
				if c.Checkpoint.Number != cp.Number || !c.Checkpoint.Hit || c.Checkpoint.HitCount != 1 {
					t.Errorf("checkpoint event %+v", c)
				}
			}
		}
		check(t, mon.DeleteCheckpoint(ctx, cp.Number))

		// Creating a temporary checkpoint resumes execution by itself.
		check(t, mon.SetRegisters(ctx, MainMemory, map[string]uint16{"PC": 0xc000}))
		ev, err = mon.resumeAndWait(ctx, func(ctx context.Context) error {
			_, err := mon.SetCheckpoint(ctx, CheckpointSpec{Start: 0xc005, Temporary: true})
			return err
		})
		expect(0xc005, ev, err)
		list, err := mon.ListCheckpoints(ctx)
		check(t, err)
		if len(list) != 0 {
			t.Errorf("temporary checkpoint was not deleted: %+v", list)
		}

		check(t, mon.SetRegisters(ctx, MainMemory, map[string]uint16{
			"PC": saved["PC"], "A": saved["A"], "X": saved["X"], "Y": saved["Y"], "SP": saved["SP"], "FL": saved["FL"],
		}))
	})

	t.Run("resources", func(t *testing.T) {
		check(t, mon.SetResourceInt(ctx, "Drive8Type", 1541))
		r, err := mon.GetResource(ctx, "Drive8Type")
		check(t, err)
		if r != (Resource{IsInt: true, Int: 1541}) {
			t.Errorf("Drive8Type %+v", r)
		}
		check(t, mon.SetResourceString(ctx, "MonitorLogFileName", "some.log"))
		r, err = mon.GetResource(ctx, "MonitorLogFileName")
		check(t, err)
		if r != (Resource{String: "some.log"}) {
			t.Errorf("MonitorLogFileName %+v", r)
		}
		if _, err := mon.GetResource(ctx, "NoSuchResource"); !errors.Is(err, ErrNotFound) {
			t.Errorf("unknown resource: %v", err)
		}
	})

	t.Run("display", func(t *testing.T) {
		disp, err := mon.GetDisplay(ctx, VICII)
		check(t, err)
		if disp.InnerWidth != 320 || disp.InnerHeight != 200 || disp.BitsPerPixel != 8 ||
			len(disp.Pixels) != disp.Width*disp.Height {
			t.Errorf("%dx%d, inner %dx%d, %d bytes", disp.Width, disp.Height, disp.InnerWidth, disp.InnerHeight, len(disp.Pixels))
		}
		pal, err := mon.GetPalette(ctx, VICII)
		check(t, err)
		if len(pal) != 16 {
			t.Errorf("%d colors", len(pal))
		}
	})

	t.Run("snapshot", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "test.vsf")
		check(t, mon.Dump(ctx, file, false, false))
		check(t, mon.WriteMemory(ctx, 0xc100, []byte{0xff}))
		pc, err := mon.Undump(ctx, file)
		check(t, err)
		got, err := mon.ReadMemory(ctx, 0xc100, 1)
		check(t, err)
		regs, err := mon.GetRegisters(ctx, MainMemory)
		check(t, err)
		if got[0] != 1 || regs["PC"] != pc {
			t.Errorf("memory % x, PC $%04x, want $%04x", got, regs["PC"], pc)
		}
	})

	t.Run("keyboard", func(t *testing.T) {
		check(t, mon.KeyboardFeed(ctx, []byte("POKE49408,99:SYS49152\r")))
		cp, err := mon.SetBreakpoint(ctx, 0xc000)
		check(t, err)
		stop, err := mon.ContinueAndWait(ctx)
		check(t, err)
		if stop.PC != 0xc000 {
			t.Errorf("stopped at $%04x", stop.PC)
		}
		check(t, mon.DeleteCheckpoint(ctx, cp.Number))
		got, err := mon.ReadMemory(ctx, 0xc100, 1)
		check(t, err)
		if got[0] != 99 {
			t.Errorf("POKE wrote %d", got[0])
		}
	})

	t.Run("ports", func(t *testing.T) {
		check(t, mon.SetResourceInt(ctx, "JoyPort2Device", 37))
		check(t, mon.SetJoyport(ctx, 1, 0x10))
		if err := mon.SetJoyport(ctx, 99, 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("unknown port: %v", err)
		}
		check(t, mon.SetUserport(ctx, 0x55))
	})

	t.Run("do and continue", func(t *testing.T) {
		// VICE sends a StoppedEvent before replying to a command only if the
		// command interrupted a running machine.
		expectRunning := func() {
			t.Helper()
			sub, err := mon.Subscribe()
			check(t, err)
			defer sub.Close()
			check(t, mon.Ping(ctx))
			ended, cancel := context.WithCancel(ctx)
			cancel() // Next then returns only events that are already queued.
			for {
				ev, err := sub.Next(ended)
				if err != nil {
					t.Fatal("machine was not running")
				}
				if _, ok := ev.(StoppedEvent); ok {
					return
				}
			}
		}
		check(t, mon.WriteMemoryAndContinue(ctx, 0xc100, []byte{0x5a}))
		expectRunning()
		got, err := mon.ReadMemoryAndContinue(ctx, 0xc100, 1)
		check(t, err)
		if got[0] != 0x5a {
			t.Errorf("got % x", got)
		}
		expectRunning()
		_, err = mon.ReadMemoryAndContinue(ctx, 0, 1, InBank(999))
		if !errors.Is(err, ErrInvalidParameter) {
			t.Errorf("invalid bank: %v", err)
		}
		expectRunning()
	})

	t.Run("autostart", func(t *testing.T) {
		// 10 SYS 2061, followed by machine code: INC $D020, JMP $080D.
		prg := []byte{0x01, 0x08, 0x0b, 0x08, 0x0a, 0x00, 0x9e, '2', '0', '6', '1', 0, 0, 0,
			0xee, 0x20, 0xd0, 0x4c, 0x0d, 0x08}
		file := filepath.Join(t.TempDir(), "test.prg")
		check(t, os.WriteFile(file, prg, 0o600))
		_, err := mon.SetBreakpoint(ctx, 0x080d)
		check(t, err)
		sub, err := mon.Subscribe()
		check(t, err)
		defer sub.Close()
		check(t, mon.Autostart(ctx, file, 0, true))
		for {
			ev, err := sub.Next(ctx)
			check(t, err)
			if s, ok := ev.(StoppedEvent); ok {
				if s.PC != 0x080d {
					t.Errorf("stopped at $%04x", s.PC)
				}
				break
			}
		}
		if err := mon.Autostart(ctx, file+".missing", 0, true); !errors.Is(err, ErrFailed) {
			t.Errorf("missing file: %v", err)
		}
	})

	t.Run("reset and quit", func(t *testing.T) {
		check(t, mon.Reset(ctx, ResetDrive8))
		check(t, mon.Reset(ctx, ResetSystem))
		check(t, mon.Quit(ctx))
	})
}

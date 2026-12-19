package vicemon

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"maps"
	"slices"
	"strings"
)

var le = binary.LittleEndian

// Memspace selects the part of the machine a command operates on.
type Memspace uint8

// Memspaces known to VICE.
const (
	MainMemory Memspace = 0
	Drive8     Memspace = 1
	Drive9     Memspace = 2
	Drive10    Memspace = 3
	Drive11    Memspace = 4
)

// MemoryOption modifies a ReadMemory or WriteMemory call.
type MemoryOption func(*memoryOptions)

type memoryOptions struct {
	memspace    Memspace
	bank        uint16
	sideEffects bool
}

// InMemspace accesses the given memspace instead of MainMemory.
func InMemspace(memspace Memspace) MemoryOption {
	return func(o *memoryOptions) { o.memspace = memspace }
}

// InBank accesses the bank with the given ID instead of bank 0, which is what
// the CPU currently sees. Bank IDs depend on the machine; see BanksAvailable.
func InBank(bank uint16) MemoryOption {
	return func(o *memoryOptions) { o.bank = bank }
}

// WithSideEffects lets the access trigger side effects, such as acknowledging
// an interrupt by reading an I/O register.
func WithSideEffects() MemoryOption {
	return func(o *memoryOptions) { o.sideEffects = true }
}

func memoryBody(start uint16, length int, opts []MemoryOption) ([]byte, error) {
	if length < 1 || int(start)+length > 0x10000 {
		return nil, fmt.Errorf("vicemon: invalid memory range: %d bytes at $%04x", length, start)
	}
	var o memoryOptions
	for _, opt := range opts {
		opt(&o)
	}
	body := []byte{boolByte(o.sideEffects)}
	body = le.AppendUint16(body, start)
	body = le.AppendUint16(body, uint16(int(start)+length-1))
	body = append(body, byte(o.memspace))
	return le.AppendUint16(body, o.bank), nil
}

// ReadMemory reads length bytes starting at start. The range must not extend
// past $ffff, as addresses are 16 bits wide on all machines. Use InBank to reach
// memory beyond 64 KiB, such as bank "ram01" of a C128.
func (v *ViceMon) ReadMemory(ctx context.Context, start uint16, length int, opts ...MemoryOption) ([]byte, error) {
	body, err := memoryBody(start, length, opts)
	if err != nil {
		return nil, err
	}
	resp, err := v.call(ctx, cmdMemoryGet, body)
	if err != nil {
		return nil, err
	}
	// The length field is 0 for a full 64 KiB, so rely on the body size.
	d := &decoder{buf: resp}
	d.u16()
	data := d.bytes(length)
	return data, d.err(cmdMemoryGet)
}

// WriteMemory writes data to memory starting at start. The range must not
// extend past $ffff, as addresses are 16 bits wide on all machines. Use InBank
// to reach memory beyond 64 KiB, such as bank "ram01" of a C128.
func (v *ViceMon) WriteMemory(ctx context.Context, start uint16, data []byte, opts ...MemoryOption) error {
	body, err := memoryBody(start, len(data), opts)
	if err != nil {
		return err
	}
	return v.exec(ctx, cmdMemorySet, append(body, data...))
}

// ReadMemoryAndContinue is like ReadMemory, but resumes execution afterwards, as
// described for DoAndContinue. If the read succeeds but resuming fails, it
// returns both the data and an error.
func (v *ViceMon) ReadMemoryAndContinue(ctx context.Context, start uint16, length int, opts ...MemoryOption) ([]byte, error) {
	var data []byte
	err := v.DoAndContinue(ctx, func(ctx context.Context) (err error) {
		data, err = v.ReadMemory(ctx, start, length, opts...)
		return err
	})
	return data, err
}

// WriteMemoryAndContinue is like WriteMemory, but resumes execution afterwards,
// as described for DoAndContinue.
func (v *ViceMon) WriteMemoryAndContinue(ctx context.Context, start uint16, data []byte, opts ...MemoryOption) error {
	return v.DoAndContinue(ctx, func(ctx context.Context) error {
		return v.WriteMemory(ctx, start, data, opts...)
	})
}

// Operation is a set of CPU operations that trigger a checkpoint.
type Operation uint8

// CPU operations, which can be combined with |.
const (
	OnLoad  Operation = 0x01
	OnStore Operation = 0x02
	OnExec  Operation = 0x04
)

// CheckpointSpec describes a checkpoint to create. The zero value of every
// field but Start is a sensible default: {Start: addr} is a breakpoint.
type CheckpointSpec struct {
	Start      uint16    // First address.
	End        uint16    // Last address, inclusive. 0 means the same as Start.
	Operations Operation // 0 means OnExec.
	Trace      bool      // Report hits with a CheckpointEvent, but do not stop.
	Disabled   bool      // Create the checkpoint disabled.
	Temporary  bool      // Delete the checkpoint when it is first hit. See SetCheckpoint.
	Memspace   Memspace
}

// Checkpoint is a breakpoint, watchpoint or tracepoint.
type Checkpoint struct {
	Number       uint32
	Hit          bool   // Set in a CheckpointEvent.
	Start        uint16 // First address.
	End          uint16 // Last address, inclusive.
	Stop         bool   // Whether a hit stops the machine.
	Enabled      bool
	Operations   Operation
	Temporary    bool
	HitCount     uint32
	IgnoreCount  uint32
	HasCondition bool
	Memspace     Memspace
}

func (d *decoder) checkpoint() Checkpoint {
	return Checkpoint{
		Number:       d.u32(),
		Hit:          d.bool(),
		Start:        d.u16(),
		End:          d.u16(),
		Stop:         d.bool(),
		Enabled:      d.bool(),
		Operations:   Operation(d.u8()),
		Temporary:    d.bool(),
		HitCount:     d.u32(),
		IgnoreCount:  d.u32(),
		HasCondition: d.bool(),
		Memspace:     Memspace(d.u8()),
	}
}

func decodeCheckpoint(body []byte) (Checkpoint, error) {
	d := &decoder{buf: body}
	cp := d.checkpoint()
	return cp, d.err("checkpoint info")
}

// SetCheckpoint creates a checkpoint. Use SetCondition to make it conditional.
//
// Contrary to its manual, VICE 3.10 resumes execution when a temporary
// checkpoint is created, like the "until" command of the text monitor. Do not
// call Continue or ContinueAndWait afterwards, as that may run past the stop.
// Instead, call Subscribe first and wait for the StoppedEvent that follows a
// ResumedEvent.
func (v *ViceMon) SetCheckpoint(ctx context.Context, spec CheckpointSpec) (Checkpoint, error) {
	if spec.End == 0 {
		spec.End = spec.Start
	}
	if spec.End < spec.Start {
		return Checkpoint{}, fmt.Errorf("vicemon: invalid checkpoint range $%04x-$%04x", spec.Start, spec.End)
	}
	if spec.Operations == 0 {
		spec.Operations = OnExec
	}
	body := le.AppendUint16(nil, spec.Start)
	body = le.AppendUint16(body, spec.End)
	body = append(body,
		boolByte(!spec.Trace),
		boolByte(!spec.Disabled),
		byte(spec.Operations),
		boolByte(spec.Temporary),
		byte(spec.Memspace),
	)
	resp, err := v.call(ctx, cmdCheckpointSet, body)
	if err != nil {
		return Checkpoint{}, err
	}
	return decodeCheckpoint(resp)
}

// SetBreakpoint creates a checkpoint that stops the machine when the main CPU
// is about to execute the instruction at address.
func (v *ViceMon) SetBreakpoint(ctx context.Context, address uint16) (Checkpoint, error) {
	return v.SetCheckpoint(ctx, CheckpointSpec{Start: address})
}

// GetCheckpoint returns the checkpoint with the given number.
func (v *ViceMon) GetCheckpoint(ctx context.Context, number uint32) (Checkpoint, error) {
	resp, err := v.call(ctx, cmdCheckpointGet, le.AppendUint32(nil, number))
	if err != nil {
		return Checkpoint{}, err
	}
	return decodeCheckpoint(resp)
}

// ListCheckpoints returns all checkpoints.
func (v *ViceMon) ListCheckpoints(ctx context.Context) ([]Checkpoint, error) {
	resps, err := v.roundTrip(ctx, cmdCheckpointList, nil)
	if err != nil {
		return nil, err
	}
	var cps []Checkpoint
	for _, resp := range resps {
		if resp.kind != respCheckpointInfo {
			continue
		}
		cp, err := decodeCheckpoint(resp.body)
		if err != nil {
			return nil, err
		}
		cps = append(cps, cp)
	}
	return cps, nil
}

// DeleteCheckpoint deletes a checkpoint.
func (v *ViceMon) DeleteCheckpoint(ctx context.Context, number uint32) error {
	return v.exec(ctx, cmdCheckpointDelete, le.AppendUint32(nil, number))
}

// EnableCheckpoint enables or disables a checkpoint.
func (v *ViceMon) EnableCheckpoint(ctx context.Context, number uint32, enabled bool) error {
	return v.exec(ctx, cmdCheckpointToggle, append(le.AppendUint32(nil, number), boolByte(enabled)))
}

// SetCondition makes a checkpoint trigger only when condition holds. The
// condition uses the syntax of the VICE text monitor, for example "A == $20".
func (v *ViceMon) SetCondition(ctx context.Context, number uint32, condition string) error {
	body, err := appendString(le.AppendUint32(nil, number), "condition", condition)
	if err != nil {
		return err
	}
	return v.exec(ctx, cmdConditionSet, body)
}

// RegisterValue is the value of the register with a machine-dependent ID.
type RegisterValue struct {
	ID    uint8
	Value uint16
}

// RegisterInfo describes a register.
type RegisterInfo struct {
	ID   uint8
	Name string
	Bits uint8 // Size in bits.
}

func (d *decoder) registers() []RegisterValue {
	count := int(d.u16())
	var regs []RegisterValue
	d.items(count, func(d *decoder) {
		regs = append(regs, RegisterValue{ID: d.u8(), Value: d.u16()})
	})
	return regs
}

// nameRegisters maps register names to values. Registers missing from infos are
// named after their ID.
func nameRegisters(infos []RegisterInfo, values []RegisterValue) map[string]uint16 {
	named := make(map[string]uint16, len(values))
	for _, val := range values {
		name := fmt.Sprintf("#%d", val.ID)
		if i := slices.IndexFunc(infos, func(r RegisterInfo) bool { return r.ID == val.ID }); i >= 0 {
			name = infos[i].Name
		}
		named[name] = val.Value
	}
	return named
}

// RegistersAvailable returns the registers of a memspace's CPU.
func (v *ViceMon) RegistersAvailable(ctx context.Context, memspace Memspace) ([]RegisterInfo, error) {
	resp, err := v.call(ctx, cmdRegistersAvailable, []byte{byte(memspace)})
	if err != nil {
		return nil, err
	}
	d := &decoder{buf: resp}
	count := int(d.u16())
	var infos []RegisterInfo
	d.items(count, func(d *decoder) {
		infos = append(infos, RegisterInfo{ID: d.u8(), Bits: d.u8(), Name: d.str()})
	})
	return infos, d.err(cmdRegistersAvailable)
}

// GetRegisters returns the registers of a memspace's CPU by name. On a C64 the
// names include A, X, Y, PC, SP and FL (the status flags).
func (v *ViceMon) GetRegisters(ctx context.Context, memspace Memspace) (map[string]uint16, error) {
	infos, err := v.RegistersAvailable(ctx, memspace)
	if err != nil {
		return nil, err
	}
	resp, err := v.call(ctx, cmdRegistersGet, []byte{byte(memspace)})
	if err != nil {
		return nil, err
	}
	d := &decoder{buf: resp}
	values := d.registers()
	return nameRegisters(infos, values), d.err(cmdRegistersGet)
}

// SetRegisters sets registers by name, ignoring case, and leaves all others
// unchanged. The CPU port registers "00" and "01" of the C64 cannot be set this
// way; use WriteMemory.
func (v *ViceMon) SetRegisters(ctx context.Context, memspace Memspace, values map[string]uint16) error {
	infos, err := v.RegistersAvailable(ctx, memspace)
	if err != nil {
		return err
	}
	body := le.AppendUint16([]byte{byte(memspace)}, uint16(len(values)))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		i := slices.IndexFunc(infos, func(r RegisterInfo) bool { return strings.EqualFold(r.Name, name) })
		if i < 0 {
			return fmt.Errorf("vicemon: unknown register %q", name)
		}
		value := values[name]
		if uint32(value)>>infos[i].Bits != 0 {
			return fmt.Errorf("vicemon: value $%x does not fit register %s", value, infos[i].Name)
		}
		body = le.AppendUint16(append(body, 3, infos[i].ID), value)
	}
	return v.exec(ctx, cmdRegistersSet, body)
}

// Dump saves a snapshot of the machine to a file, optionally with the contents
// of its ROMs and disks. VICE writes the file, so the name refers to the file
// system of the host VICE runs on.
func (v *ViceMon) Dump(ctx context.Context, filename string, saveROMs, saveDisks bool) error {
	body, err := appendString([]byte{boolByte(saveROMs), boolByte(saveDisks)}, "filename", filename)
	if err != nil {
		return err
	}
	return v.exec(ctx, cmdDump, body)
}

// Undump restores a snapshot and returns the new program counter. VICE reads
// the file, as described for Dump.
func (v *ViceMon) Undump(ctx context.Context, filename string) (pc uint16, err error) {
	body, err := appendString(nil, "filename", filename)
	if err != nil {
		return 0, err
	}
	resp, err := v.call(ctx, cmdUndump, body)
	if err != nil {
		return 0, err
	}
	d := &decoder{buf: resp}
	pc = d.u16()
	return pc, d.err(cmdUndump)
}

// Resource is the value of a VICE resource (setting).
type Resource struct {
	IsInt  bool
	Int    int32  // Value if IsInt is true.
	String string // Value if IsInt is false.
}

// GetResource returns the value of a resource.
func (v *ViceMon) GetResource(ctx context.Context, name string) (Resource, error) {
	body, err := appendString(nil, "resource name", name)
	if err != nil {
		return Resource{}, err
	}
	resp, err := v.call(ctx, cmdResourceGet, body)
	if err != nil {
		return Resource{}, err
	}
	d := &decoder{buf: resp}
	kind := d.u8()
	value := d.bytes(int(d.u8()))
	if err := d.err(cmdResourceGet); err != nil {
		return Resource{}, err
	}
	if kind == 0 {
		return Resource{String: string(value)}, nil
	}
	if kind != 1 || len(value) != 4 {
		return Resource{}, fmt.Errorf("%w: resource of type %d with %d bytes", ErrProtocol, kind, len(value))
	}
	return Resource{IsInt: true, Int: int32(le.Uint32(value))}, nil
}

// SetResourceInt sets an integer resource.
func (v *ViceMon) SetResourceInt(ctx context.Context, name string, value int32) error {
	body, err := appendString([]byte{1}, "resource name", name)
	if err != nil {
		return err
	}
	return v.exec(ctx, cmdResourceSet, le.AppendUint32(append(body, 4), uint32(value)))
}

// SetResourceString sets a string resource. VICE converts the value if the
// resource is an integer. It does not accept an empty value.
func (v *ViceMon) SetResourceString(ctx context.Context, name, value string) error {
	body, err := appendString([]byte{0}, "resource name", name)
	if err != nil {
		return err
	}
	body, err = appendString(body, "resource value", value)
	if err != nil {
		return err
	}
	return v.exec(ctx, cmdResourceSet, body)
}

// Continue leaves the monitor and resumes execution.
func (v *ViceMon) Continue(ctx context.Context) error {
	return v.exec(ctx, cmdExit, nil)
}

// DoAndContinue calls fn, then resumes execution, even if fn returns an error or
// ctx has ended. Use it to access a running machine without leaving it stopped.
// The machine stays stopped between the commands fn issues, so they see a
// consistent state. If the machine was already stopped, for example at a
// breakpoint, it resumes as well.
//
// The time limit for resuming is the one set with WithTimeout, or
// DefaultTimeout if that is disabled; the deadline of ctx does not apply. If
// both fn and resuming fail, the returned error wraps both errors.
func (v *ViceMon) DoAndContinue(ctx context.Context, fn func(context.Context) error) error {
	err := fn(ctx)

	timeout := v.timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	contErr := v.Continue(ctx)
	if contErr == nil || errors.Is(err, contErr) {
		return err // Do not report a lost connection twice.
	}
	return errors.Join(err, contErr)
}

// Step resumes execution for count instructions. If stepOver is true, a
// subroutine call counts as one instruction. Step returns when execution has
// resumed, not when it has finished; see StepAndWait.
func (v *ViceMon) Step(ctx context.Context, count uint16, stepOver bool) error {
	if count == 0 {
		return fmt.Errorf("vicemon: step count must be at least 1")
	}
	return v.exec(ctx, cmdAdvance, le.AppendUint16([]byte{boolByte(stepOver)}, count))
}

// ExecuteUntilReturn resumes execution until just after the next RTS or RTI. It
// returns when execution has resumed; see ExecuteUntilReturnAndWait.
func (v *ViceMon) ExecuteUntilReturn(ctx context.Context) error {
	return v.exec(ctx, cmdExecuteUntilReturn, nil)
}

// ContinueAndWait is like Continue, but waits until the machine stops again,
// for example at a breakpoint. Only ctx limits the wait. If ctx ends first, the
// machine keeps running.
func (v *ViceMon) ContinueAndWait(ctx context.Context) (StoppedEvent, error) {
	return v.resumeAndWait(ctx, v.Continue)
}

// StepAndWait is like Step, but waits until the machine stops again.
func (v *ViceMon) StepAndWait(ctx context.Context, count uint16, stepOver bool) (StoppedEvent, error) {
	return v.resumeAndWait(ctx, func(ctx context.Context) error { return v.Step(ctx, count, stepOver) })
}

// ExecuteUntilReturnAndWait is like ExecuteUntilReturn, but waits until the
// machine stops again.
func (v *ViceMon) ExecuteUntilReturnAndWait(ctx context.Context) (StoppedEvent, error) {
	return v.resumeAndWait(ctx, v.ExecuteUntilReturn)
}

func (v *ViceMon) resumeAndWait(ctx context.Context, resume func(context.Context) error) (StoppedEvent, error) {
	sub, err := v.Subscribe()
	if err != nil {
		return StoppedEvent{}, err
	}
	defer sub.Close()
	if err := resume(ctx); err != nil {
		return StoppedEvent{}, err
	}
	// If the machine was running, the command itself stopped it first. Ignore
	// that stop by waiting for the machine to resume.
	resumed := false
	for {
		ev, err := sub.Next(ctx)
		if err != nil {
			return StoppedEvent{}, fmt.Errorf("vicemon: waiting for stop: %w", err)
		}
		switch ev := ev.(type) {
		case ResumedEvent:
			resumed = true
		case StoppedEvent:
			if resumed {
				return ev, nil
			}
		}
	}
}

// KeyboardFeed types PETSCII text. Typing happens while the machine runs, so
// call Continue afterwards. In PETSCII, unshifted letters have the codes of
// upper case ASCII letters and Return is \r, so []byte("RUN\r") works as is.
//
// Text longer than 255 bytes is sent in several commands. VICE queues up to
// 16384 characters and silently drops text that does not fit.
func (v *ViceMon) KeyboardFeed(ctx context.Context, petscii []byte) error {
	if bytes.IndexByte(petscii, 0) >= 0 {
		return fmt.Errorf("vicemon: keyboard text must not contain zero bytes")
	}
	for chunk := range slices.Chunk(petscii, 255) {
		if err := v.exec(ctx, cmdKeyboardFeed, append([]byte{byte(len(chunk))}, chunk...)); err != nil {
			return err
		}
	}
	return nil
}

// Ping checks that VICE responds.
func (v *ViceMon) Ping(ctx context.Context) error {
	return v.exec(ctx, cmdPing, nil)
}

// Bank is a memory bank.
type Bank struct {
	ID   uint16
	Name string
}

// BanksAvailable returns the memory banks of the machine. Several names may
// refer to the same bank ID.
func (v *ViceMon) BanksAvailable(ctx context.Context) ([]Bank, error) {
	resp, err := v.call(ctx, cmdBanksAvailable, nil)
	if err != nil {
		return nil, err
	}
	d := &decoder{buf: resp}
	count := int(d.u16())
	var banks []Bank
	d.items(count, func(d *decoder) {
		banks = append(banks, Bank{ID: d.u16(), Name: d.str()})
	})
	return banks, d.err(cmdBanksAvailable)
}

// Video selects the video chip of a C128. Other machines ignore it.
type Video uint8

// Video chips of the C128.
const (
	VDC   Video = 0
	VICII Video = 1
)

// Display is the contents of the display buffer.
type Display struct {
	Width, Height           int // Size of the whole buffer, including borders.
	XOffset, YOffset        int // Position of the inner area, as reported by VICE.
	InnerWidth, InnerHeight int // Size of the inner area.
	BitsPerPixel            int

	// Pixels holds one palette index per pixel, row by row. VICE 3.10 omits
	// the last 4 pixels, which are 0 here.
	Pixels []byte
}

// GetDisplay returns the display buffer. Pixels are indices into the palette
// returned by GetPalette, so the two can be combined into an image.Paletted.
func (v *ViceMon) GetDisplay(ctx context.Context, video Video) (*Display, error) {
	resp, err := v.call(ctx, cmdDisplayGet, []byte{byte(video), 0})
	if err != nil {
		return nil, err
	}
	d := &decoder{buf: resp}
	info := &decoder{buf: d.bytes(int(d.u32()))}
	disp := &Display{
		Width:        int(info.u16()),
		Height:       int(info.u16()),
		XOffset:      int(info.u16()),
		YOffset:      int(info.u16()),
		InnerWidth:   int(info.u16()),
		InnerHeight:  int(info.u16()),
		BitsPerPixel: int(info.u8()),
	}
	size := int64(d.u32())
	d.short = d.short || info.short || size > int64(len(d.buf))+4
	if err := d.err(cmdDisplayGet); err != nil {
		return nil, err
	}
	disp.Pixels = make([]byte, size)
	copy(disp.Pixels, d.buf)
	return disp, nil
}

// GetPalette returns the current palette. It requires VICE 3.6.
func (v *ViceMon) GetPalette(ctx context.Context, video Video) (color.Palette, error) {
	resp, err := v.call(ctx, cmdPaletteGet, []byte{byte(video)})
	if err != nil {
		return nil, err
	}
	d := &decoder{buf: resp}
	count := int(d.u16())
	var palette color.Palette
	d.items(count, func(d *decoder) {
		palette = append(palette, color.RGBA{R: d.u8(), G: d.u8(), B: d.u8(), A: 0xff})
	})
	return palette, d.err(cmdPaletteGet)
}

// Info describes the running version of VICE.
type Info struct {
	Version     []byte // Version components, such as 3, 10, 0, 0.
	SVNRevision uint32 // 0 if VICE was not built from an SVN checkout.
}

// GetInfo returns the version of VICE. It requires VICE 3.6.
func (v *ViceMon) GetInfo(ctx context.Context) (Info, error) {
	resp, err := v.call(ctx, cmdViceInfo, nil)
	if err != nil {
		return Info{}, err
	}
	d := &decoder{buf: resp}
	info := Info{Version: d.bytes(int(d.u8()))}
	for i, b := range d.bytes(int(d.u8())) {
		info.SVNRevision |= uint32(b) << (8 * i)
	}
	return info, d.err(cmdViceInfo)
}

// HistoryEntry is an executed instruction.
type HistoryEntry struct {
	// Registers holds register values by name, as returned by GetRegisters.
	Registers map[string]uint16
	// Clock is the CPU clock.
	Clock uint64
	// Instruction has a fixed length. Its first byte is the opcode, which
	// determines how many of the following bytes are operands.
	Instruction []byte
}

// CPUHistory returns up to count of the instructions most recently executed by
// a memspace's CPU. It requires VICE 3.10 with CPU history support.
func (v *ViceMon) CPUHistory(ctx context.Context, memspace Memspace, count uint16) ([]HistoryEntry, error) {
	if count == 0 {
		return nil, fmt.Errorf("vicemon: history count must be at least 1")
	}
	infos, err := v.RegistersAvailable(ctx, memspace)
	if err != nil {
		return nil, err
	}
	resp, err := v.call(ctx, cmdCPUHistory, le.AppendUint32([]byte{byte(memspace)}, uint32(count)))
	if err != nil {
		return nil, err
	}
	d := &decoder{buf: resp}
	n := int(d.u32())
	var entries []HistoryEntry
	d.items(n, func(d *decoder) {
		entries = append(entries, HistoryEntry{
			Registers:   nameRegisters(infos, d.registers()),
			Clock:       d.u64(),
			Instruction: d.bytes(int(d.u8())),
		})
	})
	return entries, d.err(cmdCPUHistory)
}

// SetJoyport sets the value of a simulated joystick port. Ports count from 0,
// so port 0 is control port 1. It has an effect only if the "I/O simulation"
// device (37) is attached, for example by setting the resource JoyPort1Device.
// It requires VICE 3.6.
func (v *ViceMon) SetJoyport(ctx context.Context, port, value uint16) error {
	return v.exec(ctx, cmdJoyportSet, le.AppendUint16(le.AppendUint16(nil, port), value))
}

// SetUserport sets the value of the simulated userport. It requires VICE 3.6.
func (v *ViceMon) SetUserport(ctx context.Context, value uint16) error {
	return v.exec(ctx, cmdUserportSet, le.AppendUint16(nil, value))
}

// ResetTarget selects what Reset resets.
type ResetTarget uint8

// Reset targets.
const (
	ResetSystem  ResetTarget = 0x00 // Soft reset.
	PowerCycle   ResetTarget = 0x01 // Hard reset.
	ResetDrive8  ResetTarget = 0x08
	ResetDrive9  ResetTarget = 0x09
	ResetDrive10 ResetTarget = 0x0a
	ResetDrive11 ResetTarget = 0x0b
)

// Reset resets the machine, which then runs, or a drive, which leaves the
// machine stopped.
func (v *ViceMon) Reset(ctx context.Context, target ResetTarget) error {
	return v.exec(ctx, cmdReset, []byte{byte(target)})
}

// Autostart resets the machine and loads a program, then runs it if run is
// true. The machine is running afterwards. For a disk image, fileIndex selects
// the file to load; 0 is the default. VICE reads the file, so the name refers to
// the file system of the host VICE runs on.
func (v *ViceMon) Autostart(ctx context.Context, filename string, fileIndex uint16, run bool) error {
	body, err := appendString(le.AppendUint16([]byte{boolByte(run)}, fileIndex), "filename", filename)
	if err != nil {
		return err
	}
	return v.exec(ctx, cmdAutostart, body)
}

// Quit terminates VICE.
func (v *ViceMon) Quit(ctx context.Context) error {
	return v.exec(ctx, cmdQuit, nil)
}

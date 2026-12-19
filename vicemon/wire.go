package vicemon

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	stx                = 0x02
	apiVersion         = 0x02
	commandHeaderSize  = 11
	responseHeaderSize = 12

	// eventID is the request ID of messages not caused by a command.
	eventID = 0xffffffff

	// maxResponseBody guards against allocating absurd amounts of memory when
	// the peer is not VICE. The largest real response, a 65535 entry CPU
	// history, is a few megabytes.
	maxResponseBody = 64 << 20
)

type command uint8

const (
	cmdMemoryGet          command = 0x01
	cmdMemorySet          command = 0x02
	cmdCheckpointGet      command = 0x11
	cmdCheckpointSet      command = 0x12
	cmdCheckpointDelete   command = 0x13
	cmdCheckpointList     command = 0x14
	cmdCheckpointToggle   command = 0x15
	cmdConditionSet       command = 0x22
	cmdRegistersGet       command = 0x31
	cmdRegistersSet       command = 0x32
	cmdDump               command = 0x41
	cmdUndump             command = 0x42
	cmdResourceGet        command = 0x51
	cmdResourceSet        command = 0x52
	cmdAdvance            command = 0x71
	cmdKeyboardFeed       command = 0x72
	cmdExecuteUntilReturn command = 0x73
	cmdPing               command = 0x81
	cmdBanksAvailable     command = 0x82
	cmdRegistersAvailable command = 0x83
	cmdDisplayGet         command = 0x84
	cmdViceInfo           command = 0x85
	cmdCPUHistory         command = 0x86
	cmdPaletteGet         command = 0x91
	cmdJoyportSet         command = 0xa2
	cmdExit               command = 0xaa
	cmdUserportSet        command = 0xb2
	cmdQuit               command = 0xbb
	cmdReset              command = 0xcc
	cmdAutostart          command = 0xdd
)

var commandNames = map[command]string{
	cmdMemoryGet:          "memory get",
	cmdMemorySet:          "memory set",
	cmdCheckpointGet:      "checkpoint get",
	cmdCheckpointSet:      "checkpoint set",
	cmdCheckpointDelete:   "checkpoint delete",
	cmdCheckpointList:     "checkpoint list",
	cmdCheckpointToggle:   "checkpoint toggle",
	cmdConditionSet:       "condition set",
	cmdRegistersGet:       "registers get",
	cmdRegistersSet:       "registers set",
	cmdDump:               "dump",
	cmdUndump:             "undump",
	cmdResourceGet:        "resource get",
	cmdResourceSet:        "resource set",
	cmdAdvance:            "advance instructions",
	cmdKeyboardFeed:       "keyboard feed",
	cmdExecuteUntilReturn: "execute until return",
	cmdPing:               "ping",
	cmdBanksAvailable:     "banks available",
	cmdRegistersAvailable: "registers available",
	cmdDisplayGet:         "display get",
	cmdViceInfo:           "vice info",
	cmdCPUHistory:         "cpu history",
	cmdPaletteGet:         "palette get",
	cmdJoyportSet:         "joyport set",
	cmdExit:               "exit",
	cmdUserportSet:        "userport set",
	cmdQuit:               "quit",
	cmdReset:              "reset",
	cmdAutostart:          "autostart",
}

func (c command) String() string { return commandNames[c] }

// responseType returns the type of the response that completes the command.
func (c command) responseType() uint8 {
	switch c {
	case cmdCheckpointSet:
		return respCheckpointInfo
	case cmdRegistersSet:
		return respRegisterInfo
	}
	return uint8(c)
}

// Response types that do not simply mirror a command.
const (
	respInvalid        = 0x00
	respCheckpointInfo = 0x11
	respRegisterInfo   = 0x31
	respJam            = 0x61
	respStopped        = 0x62
	respResumed        = 0x63
)

type response struct {
	kind uint8
	code ErrorCode
	id   uint32
	body []byte
}

func encodeCommand(id uint32, cmd command, body []byte) []byte {
	buf := make([]byte, 0, commandHeaderSize+len(body))
	buf = append(buf, stx, apiVersion)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(body)))
	buf = binary.LittleEndian.AppendUint32(buf, id)
	buf = append(buf, byte(cmd))
	return append(buf, body...)
}

func readResponse(r io.Reader) (response, error) {
	var hdr [responseHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return response{}, err
	}
	if hdr[0] != stx {
		return response{}, fmt.Errorf("%w: expected STX, got 0x%02x", ErrProtocol, hdr[0])
	}
	size := binary.LittleEndian.Uint32(hdr[2:])
	if size > maxResponseBody {
		return response{}, fmt.Errorf("%w: response body of %d bytes is too large", ErrProtocol, size)
	}
	resp := response{
		kind: hdr[6],
		code: ErrorCode(hdr[7]),
		id:   binary.LittleEndian.Uint32(hdr[8:]),
		body: make([]byte, size),
	}
	if _, err := io.ReadFull(r, resp.body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return response{}, err
	}
	return resp, nil
}

// decoder consumes a message body. After reading past the end it returns zero
// values and err reports the problem, so callers check err only once.
type decoder struct {
	buf   []byte
	short bool
}

func (d *decoder) bytes(n int) []byte {
	if d.short || n > len(d.buf) {
		d.short = true
		return nil
	}
	b := d.buf[:n:n]
	d.buf = d.buf[n:]
	return b
}

func (d *decoder) u8() uint8 {
	if b := d.bytes(1); b != nil {
		return b[0]
	}
	return 0
}

func (d *decoder) bool() bool { return d.u8() != 0 }

func (d *decoder) u16() uint16 {
	if b := d.bytes(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

func (d *decoder) u32() uint32 {
	if b := d.bytes(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (d *decoder) u64() uint64 {
	if b := d.bytes(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

func (d *decoder) str() string { return string(d.bytes(int(d.u8()))) }

// items decodes count size-prefixed array items. Bytes of an item that fn does
// not consume are skipped, as they may be added by newer versions of VICE.
func (d *decoder) items(count int, fn func(*decoder)) {
	for range count {
		item := decoder{buf: d.bytes(int(d.u8()))}
		if !d.short {
			fn(&item)
		}
		if d.short = d.short || item.short; d.short {
			return
		}
	}
}

func (d *decoder) err(what any) error {
	if d.short {
		return fmt.Errorf("%w: truncated %v", ErrProtocol, what)
	}
	return nil
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// appendString appends s prefixed with its length in a single byte.
func appendString(buf []byte, what, s string) ([]byte, error) {
	if len(s) == 0 || len(s) > 255 {
		return nil, fmt.Errorf("vicemon: %s must be 1 to 255 bytes long, got %d", what, len(s))
	}
	return append(append(buf, byte(len(s))), s...), nil
}

# vicemon

A Go client for the [binary monitor protocol][manual] of the VICE Commodore
emulator, and `vicemem`, a small command line tool built on it.

The library covers every command and event of VICE 3.10 and uses only the
standard library.

[manual]: https://vice-emu.sourceforge.io/vice_13.html

Both need VICE to be started with the binary monitor enabled:

    x64sc -binarymonitor

## Command line tool

    go install github.com/larsks/vicemon/cmd/vicemem@latest

    vicemem get 0x0400 1000                              # hex dump
    vicemem set 0xd020 0                                 # black border
    vicemem --bank ram get 0xa000 0x2000 --raw > ram.bin
    vicemem set 0xa000 --file ram.bin
    vicemem --address 10.10.10.10:1234 get 0xc000 16

See `vicemem --help` for all options. The machine is running when `vicemem`
exits, even if it was stopped before. The source, in `cmd/vicemem`, also serves
as an example of using the library.

## Library

```go
import "github.com/larsks/vicemon/vicemon"

ctx := context.Background()

mon := vicemon.New() // localhost:6502
// mon := vicemon.New().WithMonitorAddress("10.10.10.10:1234")

if err := mon.Connect(ctx); err != nil {
	return err
}
defer mon.Close()

if err := mon.WriteMemory(ctx, 0xc000, []byte{0xa9, 0x42, 0x60}); err != nil {
	return err
}
if _, err := mon.SetBreakpoint(ctx, 0xc002); err != nil {
	return err
}
if err := mon.KeyboardFeed(ctx, []byte("SYS49152\r")); err != nil {
	return err
}
if _, err := mon.ContinueAndWait(ctx); err != nil {
	return err
}
regs, err := mon.GetRegisters(ctx, vicemon.MainMemory) // regs["A"] == 0x42
```

Things to know:

- **Every command stops the machine**, even `Ping`. Call `Continue` to let it
  run again. Closing the connection also does.
- To access a running program without leaving it stopped, use
  `ReadMemoryAndContinue`, `WriteMemoryAndContinue`, or `DoAndContinue` for any
  other group of commands:

  ```go
  err := mon.DoAndContinue(ctx, func(ctx context.Context) error {
  	return mon.KeyboardFeed(ctx, []byte("RUN\r"))
  })
  ```
- Creating a checkpoint with `Temporary: true` makes VICE 3.10 resume at once. See the documentation of `SetCheckpoint`.
- VICE serves one client at a time. Commands from a second client time out.
- Commands time out after 10 seconds unless the context has a deadline. Change
  this with `WithTimeout`.
- `Subscribe` returns a stream of events such as stops and checkpoint hits.
- Errors reported by VICE can be matched with `errors.Is`, for example
  `errors.Is(err, vicemon.ErrNotFound)`.

See `go doc -all ./vicemon` for the complete API.

## Testing

`go test ./...` runs against a fake server. To also test against a real
emulator, which runs without a window (this needs an SDL build of VICE):

    VICEMON_TEST_X64SC=$(which x64sc) go test ./...

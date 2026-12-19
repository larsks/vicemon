// Vicemem reads and writes the memory of a machine emulated by VICE, using the
// binary monitor. Run it with --help for usage.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/larsks/vicemon/vicemon"
)

const usage = `Usage:
  vicemem [options] get ADDRESS [LENGTH]
  vicemem [options] set ADDRESS BYTE...
  vicemem [options] set ADDRESS --file FILE

Read or write the memory of a machine emulated by VICE, which must have been
started with -binarymonitor. LENGTH defaults to 1.

Numbers are decimal, or hexadecimal if prefixed with 0x or $. Quote the $ to
protect it from the shell.

The machine is running when vicemem exits, even if it was stopped before.

Examples:
  vicemem get 0x0400 1000
  vicemem set 0xd020 0
  vicemem --bank ram get 0xa000 0x2000 --raw > ram.bin

Options:
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdin, os.Stdout)
	if err != nil && !errors.Is(err, pflag.ErrHelp) {
		fmt.Fprintf(os.Stderr, "vicemem: %s\n", strings.TrimPrefix(err.Error(), "vicemon: "))
		os.Exit(1)
	}
}

type options struct {
	address     string
	timeout     time.Duration
	bank        string
	memspace    string
	sideEffects bool
	raw         bool
	file        string
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	var opts options
	flags := pflag.NewFlagSet("vicemem", pflag.ContinueOnError)
	flags.SortFlags = false
	flags.SetOutput(stdout)
	flags.Usage = func() { fmt.Fprint(stdout, usage, flags.FlagUsages()) }
	flags.StringVarP(&opts.address, "address", "a", vicemon.DefaultAddress, "`host:port` of the binary monitor")
	flags.DurationVarP(&opts.timeout, "timeout", "t", vicemon.DefaultTimeout, "time limit for each command")
	flags.StringVarP(&opts.bank, "bank", "b", "", "memory bank `name`, such as ram, rom or io (default: as seen by the CPU)")
	flags.StringVarP(&opts.memspace, "memspace", "m", "main", "`space` to access: main, or the number of a drive (8 to 11)")
	flags.BoolVarP(&opts.sideEffects, "side-effects", "s", false, "let the access trigger side effects of I/O registers")
	flags.BoolVarP(&opts.raw, "raw", "r", false, "get: write raw bytes instead of a hex dump")
	flags.StringVarP(&opts.file, "file", "f", "", "set: read the data from `file`, or from standard input if it is -")
	if err := flags.Parse(args); err != nil {
		return err
	}

	if flags.NArg() == 0 {
		return errors.New("missing command; see --help")
	}
	name, args := flags.Arg(0), flags.Args()[1:]
	switch name {
	case "get":
		if flags.Changed("file") {
			return errors.New("--file cannot be used with get")
		}
		return get(ctx, opts, args, stdout)
	case "set":
		if flags.Changed("raw") {
			return errors.New("--raw cannot be used with set")
		}
		return set(ctx, opts, args, stdin)
	}
	return fmt.Errorf("unknown command %q; see --help", name)
}

func get(ctx context.Context, opts options, args []string, stdout io.Writer) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New("get needs an address and an optional length; see --help")
	}
	address, err := parseNumber("address", args[0], 0xffff)
	if err != nil {
		return err
	}
	length := 1
	if len(args) == 2 {
		if length, err = parseNumber("length", args[1], 0x10000); err != nil {
			return err
		}
	}

	var data []byte
	err = access(ctx, opts, func(ctx context.Context, mon *vicemon.ViceMon, memOpts []vicemon.MemoryOption) (err error) {
		data, err = mon.ReadMemory(ctx, uint16(address), length, memOpts...)
		return err
	})
	if err != nil {
		return err
	}
	if opts.raw {
		_, err = stdout.Write(data)
		return err
	}
	return hexDump(stdout, address, data)
}

func set(ctx context.Context, opts options, args []string, stdin io.Reader) error {
	if len(args) < 1 {
		return errors.New("set needs an address; see --help")
	}
	address, err := parseNumber("address", args[0], 0xffff)
	if err != nil {
		return err
	}
	data, err := input(opts.file, args[1:], stdin)
	if err != nil {
		return err
	}
	return access(ctx, opts, func(ctx context.Context, mon *vicemon.ViceMon, memOpts []vicemon.MemoryOption) error {
		return mon.WriteMemory(ctx, uint16(address), data, memOpts...)
	})
}

// input returns the data to write, from either a file or arguments.
func input(file string, args []string, stdin io.Reader) ([]byte, error) {
	if (file == "") == (len(args) == 0) {
		return nil, errors.New("set needs either bytes or --file; see --help")
	}
	if file != "" {
		r := stdin
		if file != "-" {
			f, err := os.Open(file)
			if err != nil {
				return nil, err
			}
			defer f.Close()
			r = f
		}
		// One byte more than fits in memory is enough to detect excess data.
		return io.ReadAll(io.LimitReader(r, 0x10001))
	}
	data := make([]byte, len(args))
	for i, arg := range args {
		n, err := parseNumber("byte", arg, 0xff)
		if err != nil {
			return nil, err
		}
		data[i] = byte(n)
	}
	return data, nil
}

// access connects to VICE and calls fn with the memory options selected on the
// command line, then lets the machine continue.
func access(ctx context.Context, opts options, fn func(context.Context, *vicemon.ViceMon, []vicemon.MemoryOption) error) error {
	memspace, err := parseMemspace(opts.memspace)
	if err != nil {
		return err
	}
	memOpts := []vicemon.MemoryOption{vicemon.InMemspace(memspace)}
	if opts.sideEffects {
		memOpts = append(memOpts, vicemon.WithSideEffects())
	}

	mon := vicemon.New().WithMonitorAddress(opts.address).WithTimeout(opts.timeout)
	if err := mon.Connect(ctx); err != nil {
		return err
	}
	defer mon.Close()

	return mon.DoAndContinue(ctx, func(ctx context.Context) error {
		if opts.bank != "" {
			bank, err := findBank(ctx, mon, opts.bank)
			if err != nil {
				return err
			}
			memOpts = append(memOpts, vicemon.InBank(bank))
		}
		return fn(ctx, mon, memOpts)
	})
}

// findBank returns the ID of the named bank, which depends on the machine.
func findBank(ctx context.Context, mon *vicemon.ViceMon, name string) (uint16, error) {
	banks, err := mon.BanksAvailable(ctx)
	if err != nil {
		return 0, err
	}
	var names []string
	for _, bank := range banks {
		if strings.EqualFold(bank.Name, name) {
			return bank.ID, nil
		}
		names = append(names, bank.Name)
	}
	return 0, fmt.Errorf("unknown bank %q; this machine has: %s", name, strings.Join(names, ", "))
}

func parseMemspace(s string) (vicemon.Memspace, error) {
	switch s {
	case "main":
		return vicemon.MainMemory, nil
	case "8":
		return vicemon.Drive8, nil
	case "9":
		return vicemon.Drive9, nil
	case "10":
		return vicemon.Drive10, nil
	case "11":
		return vicemon.Drive11, nil
	}
	return 0, fmt.Errorf("invalid memspace %q: must be main, 8, 9, 10 or 11", s)
}

func parseNumber(what, s string, limit int) (int, error) {
	digits, base := s, 10
	for _, prefix := range []string{"$", "0x", "0X"} {
		if rest, ok := strings.CutPrefix(s, prefix); ok {
			digits, base = rest, 16
			break
		}
	}
	n, err := strconv.ParseUint(digits, base, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q", what, s)
	}
	if n > uint64(limit) {
		return 0, fmt.Errorf("%s %s is out of range: the maximum is %d (0x%x)", what, s, limit, limit)
	}
	return int(n), nil
}

// hexDump prints 16 bytes per line, with printable ASCII on the right.
func hexDump(w io.Writer, address int, data []byte) error {
	out := bufio.NewWriter(w)
	for offset := 0; offset < len(data); offset += 16 {
		line := data[offset:min(offset+16, len(data))]
		text := make([]byte, len(line))
		for i, b := range line {
			text[i] = '.'
			if b >= 0x20 && b < 0x7f {
				text[i] = b
			}
		}
		fmt.Fprintf(out, "%04x  %-47s  %s\n", address+offset, fmt.Sprintf("% x", line), text)
	}
	return out.Flush()
}

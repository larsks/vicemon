package vicemon_test

import (
	"context"
	"fmt"
	"log"

	"github.com/larsks/vicemon/vicemon"
)

func Example() {
	ctx := context.Background()

	mon := vicemon.New().WithMonitorAddress("10.10.10.10:1234")
	if err := mon.Connect(ctx); err != nil {
		log.Fatal(err)
	}
	defer mon.Close()

	// Run until the KERNAL outputs a character, then show it.
	if _, err := mon.SetBreakpoint(ctx, 0xffd2); err != nil {
		log.Fatal(err)
	}
	stop, err := mon.ContinueAndWait(ctx)
	if err != nil {
		log.Fatal(err)
	}
	regs, err := mon.GetRegisters(ctx, vicemon.MainMemory)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("stopped at $%04x, A=$%02x\n", stop.PC, regs["A"])
}

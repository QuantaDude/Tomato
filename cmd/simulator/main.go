// Command simulator is Step 8's black-box load and race test: HTTP
// only, injected failures, exit 1 on any broken invariant. README has
// the walkthrough; the deployment needs EVAL_ENABLED=true.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/quantadude/tomato/internal/sim"
)

func main() {
	cfg, err := sim.ParseFlags(os.Args[1:], os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	os.Exit(sim.Run(ctx, *cfg, os.Stdout))
}

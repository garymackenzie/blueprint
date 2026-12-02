// Command soakreport checks a soak's samples against the agent footprint
// budget and writes the report (scripts/soak-agent.sh runs it). It exits 1
// when the agent went over budget.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/garymackenzie/blueprint/test/soak"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	b := soak.DefaultBudget
	fs := flag.NewFlagSet("soakreport", flag.ContinueOnError)
	samples := fs.String("samples", "", "CSV of samples from scripts/soak-agent.sh")
	out := fs.String("out", ".", "directory for the JSON and Markdown report")
	mode := fs.String("mode", "", "agent mode: node or cluster")
	arch := fs.String("arch", "", "where it ran, e.g. arm64, amd64, pi")
	host := fs.String("host", "", "host description for the report")
	fs.DurationVar(&b.Warmup, "warmup", b.Warmup, "ignore this long at the start")
	fs.DurationVar(&b.Window, "window", b.Window, "CPU averaging window")
	fs.Float64Var(&b.PiFactor, "pi-factor", b.PiFactor, "Pi CPU estimate factor (0 on a Pi)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *samples == "" || *mode == "" || *arch == "" {
		fmt.Fprintln(os.Stderr, "soakreport: -samples, -mode and -arch are required")
		return 2
	}
	f, err := os.Open(*samples)
	if err != nil {
		fmt.Fprintln(os.Stderr, "soakreport:", err)
		return 2
	}
	defer func() { _ = f.Close() }()
	ss, err := soak.ParseCSV(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "soakreport:", err)
		return 2
	}
	r := soak.Analyze(ss, b)
	r.Mode, r.Arch, r.Host = *mode, *arch, *host
	if err := r.WriteFiles(*out); err != nil {
		fmt.Fprintln(os.Stderr, "soakreport:", err)
		return 2
	}
	_, _ = fmt.Fprint(os.Stdout, r.Markdown())
	if !r.Passed() {
		return 1
	}
	return 0
}

// traceCounter counts the traces in every transaction of a range of Ethereum blocks and
// summarizes them as a histogram (transactions per trace count, per block group). It is
// the Go successor to the 2018 C++ traceCounter whose output (traceRes.txt, transRes.txt)
// was used in the articles "Defeating the Ethereum DDoS Attacks" and "The Trace Data Problem".
//
// Commands:
//
//	census  count every block in a range
//	sample  count randomly chosen blocks in each block group of a range
//	status  report the progress of a running (or finished) census or sample
//	report  turn the saved counts into grids, estimates, and headline numbers
//
// It talks to the node directly with trace_block (one call per block) and uses only the Go
// standard library, so it can be copied to the node's machine and built there.
package main

import (
	"fmt"
	"os"
)

func usage() {
	fmt.Fprint(os.Stderr, `Usage: traceCounter <command> [flags]

Commands:
  census   count every block in a range           (traceCounter census -h)
  sample   count random blocks in each group      (traceCounter sample -h)
  status   show progress of a census or sample    (traceCounter status -h)
  report   build grids and numbers from the data  (traceCounter report -h)
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "census":
		err = runCensus(os.Args[2:])
	case "sample":
		err = runSample(os.Args[2:])
	case "status":
		err = runStatus(os.Args[2:])
	case "report":
		err = runReport(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

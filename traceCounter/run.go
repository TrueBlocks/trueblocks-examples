package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type commonFlags struct {
	rpc     string
	data    string
	first   uint64
	last    string
	group   uint64
	workers int
}

func addCommonFlags(fs *flag.FlagSet, c *commonFlags, defFirst uint64, defLast string) {
	fs.StringVar(&c.rpc, "rpc", "http://localhost:8545", "the node's RPC endpoint (must support trace_block)")
	fs.StringVar(&c.data, "data", "./data", "folder for the saved counts and progress files")
	fs.Uint64Var(&c.first, "first", defFirst, "first block")
	fs.StringVar(&c.last, "last", defLast, "last block, or 'latest'")
	fs.Uint64Var(&c.group, "group", 50000, "blocks per group")
	fs.IntVar(&c.workers, "workers", 8, "parallel requests to the node")
}

func resolveLast(ctx context.Context, client *rpcClient, last string) (uint64, error) {
	if last == "latest" {
		return client.blockNumber(ctx)
	}
	var n uint64
	if _, err := fmt.Sscanf(last, "%d", &n); err != nil {
		return 0, fmt.Errorf("bad --last %q", last)
	}
	return n, nil
}

func runCensus(args []string) error {
	fs := flag.NewFlagSet("census", flag.ExitOnError)
	var c commonFlags
	addCommonFlags(fs, &c, 0, "4999999")
	_ = fs.Parse(args)

	client := newRPCClient(c.rpc, c.workers)
	last, err := resolveLast(context.Background(), client, c.last)
	if err != nil {
		return err
	}
	if last < c.first {
		return fmt.Errorf("--last (%d) is before --first (%d)", last, c.first)
	}
	meta := runMeta{Mode: "census", First: c.first, Last: last, GroupSize: c.group}
	if err := prepareMeta(c.data, meta); err != nil {
		return err
	}

	// Every block, in shuffled order so the rate (and so the ETA) is representative of the
	// whole range from the start instead of speeding through the small early blocks.
	planned := make([]uint64, 0, last-c.first+1)
	for b := c.first; b <= last; b++ {
		planned = append(planned, b)
	}
	rand.New(rand.NewPCG(1, 0)).Shuffle(len(planned), func(i, j int) { planned[i], planned[j] = planned[j], planned[i] })

	return execute(c, meta, planned, client)
}

func runSample(args []string) error {
	fs := flag.NewFlagSet("sample", flag.ExitOnError)
	var c commonFlags
	addCommonFlags(fs, &c, 5000000, "latest")
	perGroup := fs.Uint64("per-group", 500, "blocks sampled in each full group")
	seed := fs.Uint64("seed", 2026, "random seed (the same seed picks the same blocks)")
	_ = fs.Parse(args)

	if c.first%c.group != 0 {
		return fmt.Errorf("--first (%d) must be a multiple of --group (%d)", c.first, c.group)
	}
	client := newRPCClient(c.rpc, c.workers)
	last, err := resolveLast(context.Background(), client, c.last)
	if err != nil {
		return err
	}
	if last < c.first {
		return fmt.Errorf("--last (%d) is before --first (%d)", last, c.first)
	}
	meta := runMeta{Mode: "sample", First: c.first, Last: last, GroupSize: c.group, PerGroup: *perGroup, Seed: *seed}
	if err := prepareMeta(c.data, meta); err != nil {
		return err
	}
	if m, err := readMeta(c.data, "sample"); err == nil {
		meta = *m // a resumed run keeps the furthest last block
	}

	selection := sampleSelection(meta)
	planned := make([]uint64, 0, len(selection))
	for b := range selection {
		planned = append(planned, b)
	}
	rand.New(rand.NewPCG(meta.Seed, 1)).Shuffle(len(planned), func(i, j int) { planned[i], planned[j] = planned[j], planned[i] })

	return execute(c, meta, planned, client)
}

// groupBound is one group of the range [first, last]. key is the group's aligned start (a
// multiple of the group size, used to name files and columns); start and end are the part
// of the group inside the range, and size is the number of blocks in that part.
type groupBound struct{ key, start, end, size uint64 }

func groupBounds(first, last, groupSize uint64) []groupBound {
	var out []groupBound
	for s := first - first%groupSize; s <= last; s += groupSize {
		start, end := max(s, first), min(s+groupSize-1, last)
		out = append(out, groupBound{key: s, start: start, end: end, size: end - start + 1})
	}
	return out
}

// sampleSize is the number of blocks sampled in a group: perGroup for a full group, and
// the same rate (rounded up) for a partial one.
func sampleSize(meta runMeta, g groupBound) uint64 {
	n := (meta.PerGroup*g.size + meta.GroupSize - 1) / meta.GroupSize
	return min(max(n, 1), g.size)
}

// sampleSelection returns the blocks chosen in every group. The choice in each group depends
// only on the seed, the group's start, and its size, so it is the same on every run.
func sampleSelection(meta runMeta) map[uint64]bool {
	sel := map[uint64]bool{}
	for _, g := range groupBounds(meta.First, meta.Last, meta.GroupSize) {
		rng := rand.New(rand.NewPCG(meta.Seed, g.key))
		perm := rng.Perm(int(g.size))
		for _, off := range perm[:sampleSize(meta, g)] {
			sel[g.start+uint64(off)] = true
		}
	}
	return sel
}

// alreadySaved scans the saved data for the mode, repairs any file whose last line was cut
// short by an interruption, and returns the set of saved blocks.
func alreadySaved(dataDir, mode string, last uint64) (bitset, error) {
	done := newBitset(last + 1)
	files, err := filepath.Glob(filepath.Join(modeDir(dataDir, mode), "blocks", "*.tsv"))
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		if err := trimPartialLine(path); err != nil {
			return nil, err
		}
		if err := scanFile(path, func(r blockRecord) { done.grow(r.block); done.set(r.block) }); err != nil {
			return nil, err
		}
	}
	return done, nil
}

func trimPartialLine(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || raw[len(raw)-1] == '\n' {
		return err
	}
	keep := bytes.LastIndexByte(raw, '\n') + 1
	return os.Truncate(path, int64(keep))
}

func appendLine(path, line string) error {
	fp, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := fp.WriteString(line); err != nil {
		fp.Close()
		return err
	}
	return fp.Close()
}

type result struct {
	bc  blockCounts
	err error
}

// execute counts the planned blocks that are not saved yet, saving each as it arrives and
// rewriting progress.json every 5 seconds. The first Ctrl-C stops cleanly (requests in
// flight finish and are saved); a second Ctrl-C quits at once.
func execute(c commonFlags, meta runMeta, planned []uint64, client *rpcClient) error {
	done, err := alreadySaved(c.data, meta.Mode, meta.Last)
	if err != nil {
		return err
	}
	todo := make([]uint64, 0, len(planned))
	for _, b := range planned {
		if !done.has(b) {
			todo = append(todo, b)
		}
	}

	prog := newProgress(c.data, meta, uint64(len(planned)), uint64(len(planned)-len(todo)), c.workers)
	prog.log(fmt.Sprintf("%d blocks planned, %d already saved, %d to do, %d workers, rpc %s",
		len(planned), len(planned)-len(todo), len(todo), c.workers, c.rpc))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop() // a second signal now kills the process
	}()

	jobs := make(chan uint64)
	results := make(chan result)
	var wg sync.WaitGroup
	for i := 0; i < c.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range jobs {
				// Requests use a background context so a Ctrl-C lets them finish and be saved.
				bc, err := client.traceBlockWithRetry(context.Background(), b)
				results <- result{bc: bc, err: err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, b := range todo {
			select {
			case <-ctx.Done():
				return
			case jobs <- b:
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	errPath := filepath.Join(modeDir(c.data, meta.Mode), "errors.tsv")
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case r, ok := <-results:
			if !ok {
				interrupted := ctx.Err() != nil && prog.Done < prog.Planned
				prog.finish(interrupted)
				if interrupted {
					return errors.New("interrupted; run the same command again to continue")
				}
				return nil
			}
			if r.err != nil {
				prog.addError()
				_ = appendLine(errPath, fmt.Sprintf("%d\t%s\t%s\n", r.bc.block, time.Now().UTC().Format(time.RFC3339), r.err))
				continue
			}
			if err := appendLine(groupFile(c.data, meta.Mode, r.bc.block-r.bc.block%meta.GroupSize), formatLine(r.bc)); err != nil {
				return err
			}
			prog.addDone(r.bc)
		case <-ticker.C:
			prog.tick()
		}
	}
}

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The data folder holds one sub-folder per mode ("census" and "sample"). Each holds:
//
//	meta.json      the run's settings (range, group size, sample size, seed)
//	progress.json  progress of the current or last run, rewritten every few seconds
//	errors.tsv     blocks that failed after all retries (a rerun tries them again)
//	blocks/NNNNNNNNN.tsv  one file per block group, one line per counted block:
//
//	block <tab> nTxs <tab> nTraces <tab> nRewards <tab> histogram <tab> ms
//
// histogram lists "traceCount:nTransactions" pairs, sorted by trace count, for example
// "1:120,2:30,17122:1". An empty block has the histogram "-".

type runMeta struct {
	Mode      string `json:"mode"`
	First     uint64 `json:"first"`
	Last      uint64 `json:"last"`
	GroupSize uint64 `json:"groupSize"`
	PerGroup  uint64 `json:"perGroup,omitempty"`
	Seed      uint64 `json:"seed,omitempty"`
}

func modeDir(dataDir, mode string) string { return filepath.Join(dataDir, mode) }

func groupFile(dataDir, mode string, groupStart uint64) string {
	return filepath.Join(modeDir(dataDir, mode), "blocks", fmt.Sprintf("%09d.tsv", groupStart))
}

func readMeta(dataDir, mode string) (*runMeta, error) {
	raw, err := os.ReadFile(filepath.Join(modeDir(dataDir, mode), "meta.json"))
	if err != nil {
		return nil, err
	}
	var m runMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func writeJSONAtomic(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// prepareMeta writes meta.json for a new run, or checks that a resumed run uses the same
// settings (only the last block may grow, so a sample can be extended to a newer head).
func prepareMeta(dataDir string, want runMeta) error {
	dir := modeDir(dataDir, want.Mode)
	if err := os.MkdirAll(filepath.Join(dir, "blocks"), 0o755); err != nil {
		return err
	}
	have, err := readMeta(dataDir, want.Mode)
	if errors.Is(err, os.ErrNotExist) {
		return writeJSONAtomic(filepath.Join(dir, "meta.json"), want)
	} else if err != nil {
		return err
	}
	if have.First != want.First || have.GroupSize != want.GroupSize || have.PerGroup != want.PerGroup || have.Seed != want.Seed {
		return fmt.Errorf("existing %s data in %s used different settings (%+v); use another --data folder", want.Mode, dir, *have)
	}
	if want.Last < have.Last {
		want.Last = have.Last
	}
	return writeJSONAtomic(filepath.Join(dir, "meta.json"), want)
}

// formatLine renders one block's counts as a data line.
func formatLine(bc blockCounts) string {
	hist := map[uint64]uint64{}
	for _, n := range bc.perTx {
		hist[n]++
	}
	keys := make([]uint64, 0, len(hist))
	for k := range hist {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d:%d", k, hist[k]))
	}
	h := strings.Join(parts, ",")
	if h == "" {
		h = "-"
	}
	return fmt.Sprintf("%d\t%d\t%d\t%d\t%s\t%d\n", bc.block, len(bc.perTx), bc.nTraces, bc.nRewards, h, bc.elapsedMs)
}

// blockRecord is one parsed data line.
type blockRecord struct {
	block   uint64
	nTxs    uint64
	nTraces uint64
	hist    []histEntry
}

type histEntry struct {
	traces uint64 // traces in a transaction
	nTxs   uint64 // transactions with that many traces
}

func parseLine(line string) (blockRecord, error) {
	f := strings.Split(line, "\t")
	if len(f) < 5 {
		return blockRecord{}, fmt.Errorf("bad line %q", line)
	}
	var r blockRecord
	var err error
	if r.block, err = strconv.ParseUint(f[0], 10, 64); err != nil {
		return r, err
	}
	if r.nTxs, err = strconv.ParseUint(f[1], 10, 64); err != nil {
		return r, err
	}
	if r.nTraces, err = strconv.ParseUint(f[2], 10, 64); err != nil {
		return r, err
	}
	if f[4] != "-" {
		for _, pair := range strings.Split(f[4], ",") {
			k, v, ok := strings.Cut(pair, ":")
			if !ok {
				return r, fmt.Errorf("bad histogram %q", f[4])
			}
			var e histEntry
			if e.traces, err = strconv.ParseUint(k, 10, 64); err != nil {
				return r, err
			}
			if e.nTxs, err = strconv.ParseUint(v, 10, 64); err != nil {
				return r, err
			}
			r.hist = append(r.hist, e)
		}
	}
	return r, nil
}

// forEachRecord calls fn for every block line saved for the mode. A partial last line (from
// an interrupted write) is ignored.
func forEachRecord(dataDir, mode string, fn func(blockRecord)) error {
	files, err := filepath.Glob(filepath.Join(modeDir(dataDir, mode), "blocks", "*.tsv"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, path := range files {
		if err := scanFile(path, fn); err != nil {
			return err
		}
	}
	return nil
}

func scanFile(path string, fn func(blockRecord)) error {
	fp, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fp.Close()
	sc := bufio.NewScanner(fp)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		if rec, err := parseLine(line); err == nil {
			fn(rec)
		}
	}
	return sc.Err()
}

// bitset records which blocks are already saved, so a rerun skips them.
type bitset []uint64

func newBitset(n uint64) bitset    { return make(bitset, n/64+1) }
func (b bitset) set(i uint64)      { b[i/64] |= 1 << (i % 64) }
func (b bitset) has(i uint64) bool { return i/64 < uint64(len(b)) && b[i/64]&(1<<(i%64)) != 0 }
func (b *bitset) grow(n uint64) bitset { // ensure capacity for block n
	for uint64(len(*b)) <= n/64 {
		*b = append(*b, 0)
	}
	return *b
}

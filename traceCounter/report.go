package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The 2018 articles' definitions.
const (
	bigTx          = 249     // a transaction with at least this many traces is "huge" (the 2018 grid's last row)
	ddosFirstBlock = 2286910 // the DDoS window, from the 2018 article
	ddosLastBlock  = 2717576
)

// Headline metrics, estimated per group alongside the grid.
const (
	mTxs = iota
	mTraces
	mOneTraceTxs
	mUpTo5Txs
	mBigTxs
	mBigTraces
	mDdosBigTxs
	mDdosBigTraces
	nMetrics
)

// groupAcc accumulates one collection group: per-block sums and sums of squares of every
// grid cell and metric, so both totals (census) and estimates with errors (sample) follow.
type groupAcc struct {
	start       uint64 // the group's aligned start (its key)
	first, size uint64 // first block counted in the group, and the number of blocks
	kind        string // census or sample
	n           uint64 // blocks observed
	txSum, txSq []float64
	trSum, trSq []float64
	mSum, mSq   [nMetrics]float64
}

type accumulator struct {
	cap    int
	groups map[uint64]*groupAcc
}

func newAccumulator(cap int) *accumulator {
	return &accumulator{cap: cap, groups: map[uint64]*groupAcc{}}
}

func (a *accumulator) group(g groupBound, kind string) *groupAcc {
	if ga, ok := a.groups[g.key]; ok {
		return ga
	}
	rows := a.cap + 1
	ga := &groupAcc{start: g.key, first: g.start, size: g.size, kind: kind,
		txSum: make([]float64, rows), txSq: make([]float64, rows),
		trSum: make([]float64, rows), trSq: make([]float64, rows)}
	a.groups[g.key] = ga
	return ga
}

func (ga *groupAcc) add(rec blockRecord, cap int) {
	ga.n++
	type cell struct{ tx, tr float64 }
	cells := map[int]cell{}
	var m [nMetrics]float64
	inDdos := rec.block >= ddosFirstBlock && rec.block <= ddosLastBlock
	for _, e := range rec.hist {
		row := int(min(e.traces, uint64(cap)))
		c := cells[row]
		c.tx += float64(e.nTxs)
		c.tr += float64(e.nTxs * e.traces)
		cells[row] = c

		m[mTxs] += float64(e.nTxs)
		m[mTraces] += float64(e.nTxs * e.traces)
		if e.traces == 1 {
			m[mOneTraceTxs] += float64(e.nTxs)
		}
		if e.traces <= 5 {
			m[mUpTo5Txs] += float64(e.nTxs)
		}
		if e.traces >= bigTx {
			m[mBigTxs] += float64(e.nTxs)
			m[mBigTraces] += float64(e.nTxs * e.traces)
			if inDdos {
				m[mDdosBigTxs] += float64(e.nTxs)
				m[mDdosBigTraces] += float64(e.nTxs * e.traces)
			}
		}
	}
	for row, c := range cells {
		ga.txSum[row] += c.tx
		ga.txSq[row] += c.tx * c.tx
		ga.trSum[row] += c.tr
		ga.trSq[row] += c.tr * c.tr
	}
	for i := range m {
		ga.mSum[i] += m[i]
		ga.mSq[i] += m[i] * m[i]
	}
}

// estimate scales a group's per-block sum up to all N blocks: N * mean, with the standard
// error N * s / sqrt(n) * sqrt(1 - n/N). When every block was observed the error is zero.
func (ga *groupAcc) estimate(sum, sq float64) (est, variance float64) {
	n, N := float64(ga.n), float64(ga.size)
	if ga.n == 0 {
		return 0, 0
	}
	mean := sum / n
	est = N * mean
	if ga.n >= ga.size || ga.n < 2 {
		return est, 0
	}
	s2 := (sq - n*mean*mean) / (n - 1)
	if s2 < 0 {
		s2 = 0
	}
	variance = N * N * s2 / n * (1 - n/N)
	return est, variance
}

type topTx struct{ traces, block uint64 }

func runReport(args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	data := fs.String("data", "./data", "folder with the saved counts")
	out := fs.String("out", "./report", "folder for the report files")
	group := fs.Uint64("group", 50000, "blocks per column (a multiple of the collection group size)")
	cap := fs.Int("cap", 249, "last row of the grid; transactions with more traces are counted in it")
	verify := fs.String("verify", "", "folder with the 2018 transRes.txt and traceRes.txt to compare the census against")
	simulate := fs.Bool("simulate", false, "also estimate the census range from a simulated sample and compare it with the exact counts")
	perGroup := fs.Uint64("per-group", 500, "with --simulate: blocks sampled per group")
	seed := fs.Uint64("seed", 2026, "with --simulate: random seed")
	_ = fs.Parse(args)

	census, censusErr := readMeta(*data, "census")
	sample, sampleErr := readMeta(*data, "sample")
	if censusErr != nil && sampleErr != nil {
		return fmt.Errorf("no census or sample data under %s", *data)
	}

	collect := uint64(0)
	for _, m := range []*runMeta{census, sample} {
		if m == nil {
			continue
		}
		if collect != 0 && m.GroupSize != collect {
			return errors.New("census and sample used different group sizes")
		}
		collect = m.GroupSize
	}
	if *group%collect != 0 {
		return fmt.Errorf("--group (%d) must be a multiple of the collection group size (%d)", *group, collect)
	}

	acc := newAccumulator(*cap)
	sim := newAccumulator(*cap)
	var top []topTx
	noteTop := func(rec blockRecord) {
		for _, e := range rec.hist {
			if e.traces >= 1000 {
				top = append(top, topTx{e.traces, rec.block})
			}
		}
	}

	// Census groups: every saved block in the census range.
	censusGroups := map[uint64]groupBound{}
	if census != nil {
		for _, g := range groupBounds(census.First, census.Last, census.GroupSize) {
			censusGroups[g.key] = g
		}
		var simSel map[uint64]bool
		if *simulate {
			simSel = sampleSelection(runMeta{First: census.First, Last: census.Last, GroupSize: census.GroupSize, PerGroup: *perGroup, Seed: *seed})
		}
		err := forEachRecord(*data, "census", func(rec blockRecord) {
			g, ok := censusGroups[rec.block-rec.block%census.GroupSize]
			if !ok || rec.block < census.First || rec.block > census.Last {
				return
			}
			acc.group(g, "census").add(rec, *cap)
			noteTop(rec)
			if simSel[rec.block] {
				sim.group(g, "sample").add(rec, *cap)
			}
		})
		if err != nil {
			return err
		}
	}

	// Sample groups: only the chosen blocks, and only where the census does not already cover.
	if sample != nil {
		sel := sampleSelection(*sample)
		sampleGroups := map[uint64]groupBound{}
		for _, g := range groupBounds(sample.First, sample.Last, sample.GroupSize) {
			if _, covered := censusGroups[g.key]; !covered {
				sampleGroups[g.key] = g
			}
		}
		err := forEachRecord(*data, "sample", func(rec blockRecord) {
			g, ok := sampleGroups[rec.block-rec.block%sample.GroupSize]
			if !ok || !sel[rec.block] {
				return
			}
			acc.group(g, "sample").add(rec, *cap)
			noteTop(rec)
		})
		if err != nil {
			return err
		}
	}

	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	cols := columns(acc, *group)
	if err := writeGrids(*out, acc, cols, *cap); err != nil {
		return err
	}

	var sb strings.Builder
	writeSummary(&sb, acc, cols, top, census, sample)
	if *simulate && census != nil {
		writeSimulation(&sb, acc, sim, *perGroup, *seed)
	}
	if *verify != "" {
		if err := writeVerify(&sb, acc, *verify, *group, *cap); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(*out, "summary.txt"), []byte(sb.String()), 0o644); err != nil {
		return err
	}
	fmt.Print(sb.String())
	fmt.Printf("\nFiles written to %s: transRes.tsv, traceRes.tsv, transRes_se.tsv, traceRes_se.tsv, groups.tsv, summary.txt\n", *out)
	return nil
}

// column is one report column: the collection groups it combines.
type column struct {
	start, end uint64
	groups     []*groupAcc
}

func columns(acc *accumulator, width uint64) []column {
	starts := make([]uint64, 0, len(acc.groups))
	for s := range acc.groups {
		starts = append(starts, s)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })

	var cols []column
	for _, s := range starts {
		ga := acc.groups[s]
		colStart := s - s%width
		if len(cols) == 0 || cols[len(cols)-1].start != colStart {
			cols = append(cols, column{start: colStart})
		}
		c := &cols[len(cols)-1]
		c.groups = append(c.groups, ga)
		c.end = ga.first + ga.size - 1
	}
	return cols
}

// cellEstimate adds the groups' estimates for one grid row (or metric) in a column.
func (c column) estimate(pick func(*groupAcc) (float64, float64)) (est, se float64) {
	var v float64
	for _, ga := range c.groups {
		sum, sq := pick(ga)
		e, variance := ga.estimate(sum, sq)
		est += e
		v += variance
	}
	return est, math.Sqrt(v)
}

func writeGrids(out string, acc *accumulator, cols []column, cap int) error {
	type grid struct {
		name string
		pick func(ga *groupAcc, row int) (float64, float64)
	}
	grids := []grid{
		{"transRes", func(ga *groupAcc, r int) (float64, float64) { return ga.txSum[r], ga.txSq[r] }},
		{"traceRes", func(ga *groupAcc, r int) (float64, float64) { return ga.trSum[r], ga.trSq[r] }},
	}
	for _, g := range grids {
		var est, se strings.Builder
		for row := 0; row <= cap; row++ {
			for i, c := range cols {
				if i > 0 {
					est.WriteByte('\t')
					se.WriteByte('\t')
				}
				e, s := c.estimate(func(ga *groupAcc) (float64, float64) { return g.pick(ga, row) })
				est.WriteString(strconv.FormatFloat(math.Round(e), 'f', 0, 64))
				se.WriteString(strconv.FormatFloat(math.Round(s), 'f', 0, 64))
			}
			est.WriteByte('\n')
			se.WriteByte('\n')
		}
		if err := os.WriteFile(filepath.Join(out, g.name+".tsv"), []byte(est.String()), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(out, g.name+"_se.tsv"), []byte(se.String()), 0o644); err != nil {
			return err
		}
	}

	fp, err := os.Create(filepath.Join(out, "groups.tsv"))
	if err != nil {
		return err
	}
	defer fp.Close()
	w := bufio.NewWriter(fp)
	fmt.Fprintln(w, "col\tfirstBlock\tlastBlock\tblocks\tobserved\tkind\ttxs\ttxs_se\ttraces\ttraces_se")
	for i, c := range cols {
		var blocks, observed uint64
		kinds := map[string]bool{}
		for _, ga := range c.groups {
			blocks += ga.size
			observed += ga.n
			kinds[ga.kind] = true
		}
		kind := "census"
		if kinds["sample"] {
			kind = "sample"
			if kinds["census"] {
				kind = "mixed"
			}
		}
		tx, txSe := c.estimate(func(ga *groupAcc) (float64, float64) { return ga.mSum[mTxs], ga.mSq[mTxs] })
		tr, trSe := c.estimate(func(ga *groupAcc) (float64, float64) { return ga.mSum[mTraces], ga.mSq[mTraces] })
		fmt.Fprintf(w, "%d\t%d\t%d\t%d\t%d\t%s\t%.0f\t%.0f\t%.0f\t%.0f\n", i, c.groups[0].first, c.end, blocks, observed, kind, tx, txSe, tr, trSe)
	}
	return w.Flush()
}

// totals adds the estimates of a metric across all groups.
func totals(acc *accumulator, metric int, filter func(*groupAcc) bool) (est, se float64) {
	var v float64
	for _, ga := range acc.groups {
		if filter != nil && !filter(ga) {
			continue
		}
		e, variance := ga.estimate(ga.mSum[metric], ga.mSq[metric])
		est += e
		v += variance
	}
	return est, math.Sqrt(v)
}

func fmtEst(est, se float64) string {
	if se < 0.5 {
		return commas(uint64(math.Round(est)))
	}
	return fmt.Sprintf("%s ± %s (%.2f%%)", commas(uint64(math.Round(est))), commas(uint64(math.Round(se))), 100*se/math.Max(est, 1))
}

func pct(a, b float64) string {
	if b == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.4f%%", 100*a/b)
}

func writeSummary(sb *strings.Builder, acc *accumulator, cols []column, top []topTx, census, sample *runMeta) {
	var blocks, observed, censusGroups, sampleGroups uint64
	for _, ga := range acc.groups {
		blocks += ga.size
		observed += ga.n
		if ga.kind == "census" {
			censusGroups++
		} else {
			sampleGroups++
		}
	}
	fmt.Fprintf(sb, "Coverage\n")
	if census != nil {
		fmt.Fprintf(sb, "  census: blocks %s to %s (%d groups)\n", commas(census.First), commas(census.Last), censusGroups)
	}
	if sample != nil {
		fmt.Fprintf(sb, "  sample: blocks %s to %s, %d per group, seed %d (%d groups)\n", commas(sample.First), commas(sample.Last), sample.PerGroup, sample.Seed, sampleGroups)
	}
	fmt.Fprintf(sb, "  %s blocks represented, %s observed, %d report columns\n", commas(blocks), commas(observed), len(cols))
	for _, ga := range acc.groups {
		if ga.kind == "census" && ga.n < ga.size {
			fmt.Fprintf(sb, "  NOTE: census group %s has %s of %s blocks; it is estimated as a random sample\n", commas(ga.start), commas(ga.n), commas(ga.size))
		}
	}

	txs, txsSe := totals(acc, mTxs, nil)
	trs, trsSe := totals(acc, mTraces, nil)
	one, oneSe := totals(acc, mOneTraceTxs, nil)
	le5, le5Se := totals(acc, mUpTo5Txs, nil)
	bigT, bigTSe := totals(acc, mBigTxs, nil)
	bigR, bigRSe := totals(acc, mBigTraces, nil)
	ddT, ddTSe := totals(acc, mDdosBigTxs, nil)
	ddR, ddRSe := totals(acc, mDdosBigTraces, nil)

	fmt.Fprintf(sb, "\nHeadline numbers (± is one standard error from sampling; none for census-only figures)\n")
	fmt.Fprintf(sb, "  transactions:                      %s\n", fmtEst(txs, txsSe))
	fmt.Fprintf(sb, "  traces:                            %s\n", fmtEst(trs, trsSe))
	fmt.Fprintf(sb, "  traces per transaction:            %.4f\n", trs/math.Max(txs, 1))
	fmt.Fprintf(sb, "  1-trace transactions:              %s  = %s of transactions\n", fmtEst(one, oneSe), pct(one, txs))
	fmt.Fprintf(sb, "  transactions with <= 5 traces:     %s  = %s\n", fmtEst(le5, le5Se), pct(le5, txs))
	fmt.Fprintf(sb, "  transactions with %d+ traces:     %s  = %s of transactions\n", bigTx, fmtEst(bigT, bigTSe), pct(bigT, txs))
	fmt.Fprintf(sb, "    their traces:                    %s  = %s of traces\n", fmtEst(bigR, bigRSe), pct(bigR, trs))
	fmt.Fprintf(sb, "  %d+ in the DDoS window (%s-%s):\n", bigTx, commas(ddosFirstBlock), commas(ddosLastBlock))
	fmt.Fprintf(sb, "    transactions:                    %s  = %s of transactions\n", fmtEst(ddT, ddTSe), pct(ddT, txs))
	fmt.Fprintf(sb, "    traces:                          %s  = %s of traces\n", fmtEst(ddR, ddRSe), pct(ddR, trs))

	sort.Slice(top, func(i, j int) bool { return top[i].traces > top[j].traces })
	fmt.Fprintf(sb, "\nLargest transactions observed (traces, block)\n")
	for i, t := range top {
		if i == 25 {
			break
		}
		fmt.Fprintf(sb, "  %12s  block %s\n", commas(t.traces), commas(t.block))
	}
}

// writeSimulation compares estimates from a simulated sample of the census with the exact census.
func writeSimulation(sb *strings.Builder, exact, sim *accumulator, perGroup, seed uint64) {
	fmt.Fprintf(sb, "\nSampling test: the census range estimated from %d blocks per group (seed %d) vs. the exact count\n", perGroup, seed)
	names := []string{"transactions", "traces", "1-trace transactions", "<= 5 trace transactions", "249+ transactions", "249+ traces", "249+ DDoS-window transactions", "249+ DDoS-window traces"}
	for m := 0; m < nMetrics; m++ {
		ex, _ := totals(exact, m, func(ga *groupAcc) bool { return ga.kind == "census" })
		est, se := totals(sim, m, nil)
		z := 0.0
		if se > 0 {
			z = (est - ex) / se
		}
		fmt.Fprintf(sb, "  %-30s exact %15s  estimate %s  off by %s (%.2f standard errors)\n",
			names[m], commas(uint64(ex)), fmtEst(est, se), pct(est-ex, ex), z)
	}

	within, cells := 0, 0
	for start, sg := range sim.groups {
		eg := exact.groups[start]
		for r := range sg.txSum {
			if eg.txSum[r] == 0 {
				continue
			}
			cells++
			est, v := sg.estimate(sg.txSum[r], sg.txSq[r])
			if math.Abs(est-eg.txSum[r]) <= 2*math.Sqrt(v)+0.5 {
				within++
			}
		}
	}
	fmt.Fprintf(sb, "  grid cells (transactions) within 2 standard errors of exact: %d of %d (%s)\n", within, cells, pct(float64(within), float64(cells)))
}

// writeVerify compares the census grid with the 2018 grid, cell by cell.
func writeVerify(sb *strings.Builder, acc *accumulator, dir string, group uint64, cap int) error {
	if group != 50000 || cap != 249 {
		return errors.New("--verify needs --group 50000 and --cap 249 (the 2018 layout)")
	}
	type grid struct {
		file string
		pick func(*groupAcc, int) float64
	}
	for _, g := range []grid{
		{"transRes.txt", func(ga *groupAcc, r int) float64 { return ga.txSum[r] }},
		{"traceRes.txt", func(ga *groupAcc, r int) float64 { return ga.trSum[r] }},
	} {
		old, err := readGrid(filepath.Join(dir, g.file))
		if err != nil {
			return err
		}
		type diff struct {
			row, col  int
			ours, old float64
		}
		var diffs []diff
		compared := 0
		var oursTotal, oldTotal float64
		for col := 0; col < len(old[0]); col++ {
			ga, ok := acc.groups[uint64(col)*group]
			if !ok || ga.kind != "census" || ga.n < ga.size {
				continue
			}
			for row := 0; row < len(old) && row <= cap; row++ {
				compared++
				ours := g.pick(ga, row)
				oursTotal += ours
				oldTotal += old[row][col]
				if ours != old[row][col] {
					diffs = append(diffs, diff{row, col, ours, old[row][col]})
				}
			}
		}
		fmt.Fprintf(sb, "\nComparison with 2018 %s: %d cells compared, %d differ; total ours %s vs 2018 %s\n",
			g.file, compared, len(diffs), commas(uint64(oursTotal)), commas(uint64(oldTotal)))
		sort.Slice(diffs, func(i, j int) bool {
			return math.Abs(diffs[i].ours-diffs[i].old) > math.Abs(diffs[j].ours-diffs[j].old)
		})
		for i, d := range diffs {
			if i == 15 {
				break
			}
			fmt.Fprintf(sb, "  traces %3d, blocks %s-%s: ours %s, 2018 %s\n", d.row, commas(uint64(d.col)*group), commas(uint64(d.col+1)*group-1), commas(uint64(d.ours)), commas(uint64(d.old)))
		}
	}
	return nil
}

func readGrid(path string) ([][]float64, error) {
	fp, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fp.Close()
	var out [][]float64
	sc := bufio.NewScanner(fp)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		fields := strings.Split(strings.TrimRight(sc.Text(), "\r\t "), "\t")
		row := make([]float64, len(fields))
		for i, f := range fields {
			v, err := strconv.ParseFloat(strings.TrimSpace(f), 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			row[i] = v
		}
		out = append(out, row)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s is empty", path)
	}
	return out, sc.Err()
}

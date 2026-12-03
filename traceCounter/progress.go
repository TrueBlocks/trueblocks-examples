package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// progressFile is what progress.json holds. It is rewritten every 5 seconds while a run is
// going, and once more when it ends, so `traceCounter status` (or `cat progress.json`) can
// report on a run from another shell.
type progressFile struct {
	Mode         string    `json:"mode"`
	First        uint64    `json:"first"`
	Last         uint64    `json:"last"`
	Workers      int       `json:"workers"`
	Planned      uint64    `json:"planned"`
	SavedAtStart uint64    `json:"savedAtStart"`
	Done         uint64    `json:"done"`
	DoneThisRun  uint64    `json:"doneThisRun"`
	Errors       uint64    `json:"errors"`
	Txs          uint64    `json:"txsThisRun"`
	Traces       uint64    `json:"tracesThisRun"`
	MaxTraces    uint64    `json:"maxTracesInOneTx"`
	MaxBlock     uint64    `json:"maxTracesBlock"`
	LastBlock    uint64    `json:"lastBlockSaved"`
	AvgMs        float64   `json:"avgMsPerBlock"`
	RateRecent   float64   `json:"blocksPerSecondRecent"`
	RateRun      float64   `json:"blocksPerSecondRun"`
	EtaSeconds   float64   `json:"etaSeconds"`
	EtaAt        time.Time `json:"etaAt,omitempty"`
	StartedAt    time.Time `json:"startedAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	State        string    `json:"state"` // running, finished, interrupted
}

type rateSample struct {
	at   time.Time
	done uint64
}

type progress struct {
	progressFile
	path    string
	logPath string
	msTotal int64
	recent  []rateSample // the last minute, one sample per tick
	lastLog time.Time
}

func newProgress(dataDir string, meta runMeta, planned, saved uint64, workers int) *progress {
	now := time.Now().UTC()
	p := &progress{
		progressFile: progressFile{
			Mode: meta.Mode, First: meta.First, Last: meta.Last, Workers: workers,
			Planned: planned, SavedAtStart: saved, Done: saved,
			StartedAt: now, UpdatedAt: now, State: "running",
		},
		path:    filepath.Join(modeDir(dataDir, meta.Mode), "progress.json"),
		logPath: filepath.Join(modeDir(dataDir, meta.Mode), "progress.log"),
		recent:  []rateSample{{at: now, done: 0}},
		lastLog: now,
	}
	p.write()
	return p
}

func (p *progress) addDone(bc blockCounts) {
	p.Done++
	p.DoneThisRun++
	p.LastBlock = bc.block
	p.Txs += uint64(len(bc.perTx))
	p.Traces += bc.nTraces
	p.msTotal += bc.elapsedMs
	for _, n := range bc.perTx {
		if n > p.MaxTraces {
			p.MaxTraces, p.MaxBlock = n, bc.block
		}
	}
}

func (p *progress) addError() { p.Errors++ }

// tick updates rates and the ETA, rewrites progress.json, and logs a line every 30 seconds.
func (p *progress) tick() {
	now := time.Now().UTC()
	p.recent = append(p.recent, rateSample{at: now, done: p.DoneThisRun})
	for len(p.recent) > 2 && now.Sub(p.recent[0].at) > time.Minute {
		p.recent = p.recent[1:]
	}
	if span := now.Sub(p.recent[0].at).Seconds(); span > 0 {
		p.RateRecent = float64(p.DoneThisRun-p.recent[0].done) / span
	}
	if span := now.Sub(p.StartedAt).Seconds(); span > 0 {
		p.RateRun = float64(p.DoneThisRun) / span
	}
	if p.DoneThisRun > 0 {
		p.AvgMs = float64(p.msTotal) / float64(p.DoneThisRun)
	}
	rate := p.RateRecent
	if rate <= 0 {
		rate = p.RateRun
	}
	if remaining := p.Planned - p.Done; rate > 0 {
		p.EtaSeconds = float64(remaining) / rate
		p.EtaAt = now.Add(time.Duration(p.EtaSeconds * float64(time.Second)))
	}
	p.UpdatedAt = now
	p.write()

	if now.Sub(p.lastLog) >= 30*time.Second {
		p.lastLog = now
		p.log(p.summary())
	}
}

func (p *progress) finish(interrupted bool) {
	p.tick()
	p.State = "finished"
	p.EtaSeconds = 0
	if interrupted {
		p.State = "interrupted"
	}
	p.write()
	p.log(p.summary())
}

func (p *progress) write() { _ = writeJSONAtomic(p.path, p.progressFile) }

// log prints a line to the terminal and appends it to progress.log.
func (p *progress) log(msg string) {
	line := fmt.Sprintf("%s [%s] %s", time.Now().Format("2006-01-02 15:04:05"), p.Mode, msg)
	fmt.Fprintln(os.Stderr, line)
	_ = appendLine(p.logPath, line+"\n")
}

func (p *progressFile) summary() string {
	pct := 0.0
	if p.Planned > 0 {
		pct = 100 * float64(p.Done) / float64(p.Planned)
	}
	s := fmt.Sprintf("%s: %s of %s blocks (%.2f%%), %.1f blocks/s, %.0f ms/block, errors %d",
		p.State, commas(p.Done), commas(p.Planned), pct, p.RateRecent, p.AvgMs, p.Errors)
	if p.State == "running" && p.EtaSeconds > 0 {
		s += fmt.Sprintf(", ETA %s (%s local)", humanDuration(p.EtaSeconds), p.EtaAt.Local().Format("Jan 2 15:04"))
	}
	return s
}

// humanDuration shows a duration in hours and in days, e.g. "5.25 hours (0.22 days)".
func humanDuration(seconds float64) string {
	h := seconds / 3600
	if h < 1 {
		return fmt.Sprintf("%.0f minutes (%.2f hours, %.3f days)", seconds/60, h, h/24)
	}
	return fmt.Sprintf("%.2f hours (%.2f days)", h, h/24)
}

func commas(n uint64) string {
	s := fmt.Sprintf("%d", n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	data := fs.String("data", "./data", "folder for the saved counts and progress files")
	_ = fs.Parse(args)

	found := false
	for _, mode := range []string{"census", "sample"} {
		var p progressFile
		raw, err := os.ReadFile(filepath.Join(modeDir(*data, mode), "progress.json"))
		if err != nil {
			continue
		}
		found = true
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		age := time.Since(p.UpdatedAt)
		fmt.Printf("%s (blocks %s to %s, %d workers)\n", mode, commas(p.First), commas(p.Last), p.Workers)
		fmt.Printf("  %s\n", p.summary())
		fmt.Printf("  this run: %s blocks, %s transactions, %s traces; largest transaction %s traces (block %s)\n",
			commas(p.DoneThisRun), commas(p.Txs), commas(p.Traces), commas(p.MaxTraces), commas(p.MaxBlock))
		fmt.Printf("  started %s, elapsed %s, last update %s ago\n",
			p.StartedAt.Local().Format("Jan 2 15:04"), humanDuration(p.UpdatedAt.Sub(p.StartedAt).Seconds()), age.Round(time.Second))
		if p.State == "running" && age > 30*time.Second {
			fmt.Printf("  WARNING: no update for %s; the process is probably not running (it may have been killed)\n", age.Round(time.Second))
		}
	}
	if !found {
		fmt.Printf("no progress files under %s\n", *data)
	}
	return nil
}

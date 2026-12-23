package engine

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func benchmarkCompactionRun(b *testing.B, bounded bool) {
	b.Helper()
	b.ReportAllocs()
	b.StopTimer()
	const (
		target = int64(4096)
		steps  = 4
		keys   = 100
	)
	var budget int64
	for i := 0; i < b.N; i++ {
		fs := vfs.NewMem()
		log, _, err := manifest.Open(fs, manifest.Options{})
		if err != nil {
			b.Fatal(err)
		}
		vs := NewVersionSet(fs, log)
		val := bytes.Repeat([]byte("compaction-budget-bench-"), 8)
		for batch := 0; batch < steps; batch++ {
			mt := memtable.New(nil)
			for j := 0; j < keys; j++ {
				key := fmt.Sprintf("k%03d", j)
				if err := mt.Add([]byte(key), ^uint64(batch+1), val); err != nil {
					b.Fatal(err)
				}
			}
			if _, err := FlushSSTable(mt, vs, FlushOptions{}); err != nil {
				b.Fatal(err)
			}
		}
		job := pickCompaction(vs.Current(), steps, target)
		if job == nil {
			b.Fatal("job L0 tidak terpilih")
		}
		budget = 0
		if bounded {
			budget = estimateCompactionJobBytes(job.inputs, target)
		}
		e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true,
			TargetFileSize: target, CompactionMemoryBytes: budget,
		}}
		b.StartTimer()
		if err := e.runCompaction(job); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		_ = log.Close()
	}
	if bounded {
		b.ReportMetric(float64(budget), "budget-B")
	}
}

func BenchmarkCompactionBudget_runLegacy(b *testing.B) {
	benchmarkCompactionRun(b, false)
}

func BenchmarkCompactionBudget_runBudgeted(b *testing.B) {
	benchmarkCompactionRun(b, true)
}

func BenchmarkCompactionBudget_pick(b *testing.B) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)
	for batch := 0; batch < 4; batch++ {
		mt := memtable.New(nil)
		for j := 0; j < 100; j++ {
			if err := mt.Add([]byte(fmt.Sprintf("k%03d", j)), ^uint64(batch+1), []byte("value")); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := FlushSSTable(mt, vs, FlushOptions{}); err != nil {
			b.Fatal(err)
		}
	}
	v := vs.Current()
	job := pickCompaction(v, 4, 4096)
	if job == nil {
		b.Fatal("job L0 tidak terpilih")
	}
	budget := estimateCompactionJobBytes(job.inputs, 4096)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := pickCompactionBudgeted(v, 4, 4096, budget); err != nil {
			b.Fatal(err)
		}
	}
}

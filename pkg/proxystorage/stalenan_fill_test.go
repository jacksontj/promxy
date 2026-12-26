package proxystorage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"

	"github.com/jacksontj/promxy/pkg/promapi"
)

// readPoint is a decoded sample: timestamp, value (with StaleNaN flagged
// separately since NaN != NaN), and whether the point was a histogram.
type readPoint struct {
	t     int64
	v     float64
	stale bool
	hist  bool
}

// drainSeriesSet flattens a SeriesSet into per-series point slices keyed by the
// series' label string, so assertions don't depend on iterator plumbing.
func drainSeriesSet(t *testing.T, ss storage.SeriesSet) map[string][]readPoint {
	t.Helper()
	out := map[string][]readPoint{}
	for ss.Next() {
		s := ss.At()
		var pts []readPoint
		it := s.Iterator(nil)
		for vt := it.Next(); vt != chunkenc.ValNone; vt = it.Next() {
			switch vt {
			case chunkenc.ValFloat:
				ts, v := it.At()
				pts = append(pts, readPoint{t: ts, v: v, stale: value.IsStaleNaN(v)})
			case chunkenc.ValHistogram, chunkenc.ValFloatHistogram:
				ts, fh := it.AtFloatHistogram(nil)
				pts = append(pts, readPoint{t: ts, v: fh.Sum, hist: true})
			}
		}
		if err := it.Err(); err != nil {
			t.Fatalf("iterator error: %v", err)
		}
		out[s.Labels().String()] = pts
	}
	if err := ss.Err(); err != nil {
		t.Fatalf("series set error: %v", err)
	}
	return out
}

func oneSeriesSet(samples []chunks.Sample) storage.SeriesSet {
	s := promapi.NewSeries(labels.FromStrings(model.MetricNameLabel, "foo"), samples)
	return promapi.NewSeriesSet([]storage.Series{s}, nil, nil)
}

func assertSorted(t *testing.T, pts []readPoint) {
	t.Helper()
	for i := 1; i < len(pts); i++ {
		if pts[i-1].t > pts[i].t {
			t.Fatalf("samples out of timestamp order at index %d: %d > %d", i, pts[i-1].t, pts[i].t)
		}
	}
}

// TestFillStaleNaNGapsSparseWideRange is the regression test for the removed
// `expected <= len(present)+10_000` bound: an 11k-step range holding a single
// sample used to skip the fill entirely, letting the engine's lookback bleed
// that sample forward across the whole range.
func TestFillStaleNaNGapsSparseWideRange(t *testing.T) {
	const (
		start    = int64(0)
		interval = int64(1000)
		steps    = 11000
	)
	end := start + interval*(steps-1)
	hitTs := start + interval*5000

	in := oneSeriesSet([]chunks.Sample{promapi.FloatSample(hitTs, 1)})
	got := drainSeriesSet(t, fillStaleNaNGaps(in, start, end, interval))

	pts := got[`{__name__="foo"}`]
	if len(pts) != steps {
		t.Fatalf("got %d samples, want %d (fill was skipped)", len(pts), steps)
	}
	assertSorted(t, pts)
	for i, p := range pts {
		wantTs := start + interval*int64(i)
		if p.t != wantTs {
			t.Fatalf("sample %d has ts %d, want %d", i, p.t, wantTs)
		}
		if p.t == hitTs {
			if p.stale || p.v != 1 {
				t.Fatalf("real sample at %d was overwritten: %+v", hitTs, p)
			}
			continue
		}
		if !p.stale {
			t.Fatalf("step %d (ts %d) is not a StaleNaN marker: %+v", i, p.t, p)
		}
	}
}

// TestFillStaleNaNGapsDense verifies a series covering every step is returned
// unchanged — no markers inserted, values preserved.
func TestFillStaleNaNGapsDense(t *testing.T) {
	const (
		start    = int64(1000)
		interval = int64(500)
		steps    = 20
	)
	end := start + interval*(steps-1)

	var src []chunks.Sample
	for i := 0; i < steps; i++ {
		src = append(src, promapi.FloatSample(start+interval*int64(i), float64(i)))
	}

	got := drainSeriesSet(t, fillStaleNaNGaps(oneSeriesSet(src), start, end, interval))
	pts := got[`{__name__="foo"}`]
	if len(pts) != steps {
		t.Fatalf("got %d samples, want %d", len(pts), steps)
	}
	assertSorted(t, pts)
	for i, p := range pts {
		if p.stale {
			t.Fatalf("unexpected StaleNaN at index %d (ts %d)", i, p.t)
		}
		if p.t != start+interval*int64(i) || p.v != float64(i) {
			t.Fatalf("sample %d = %+v, want ts %d value %d", i, p, start+interval*int64(i), i)
		}
	}
}

// TestFillStaleNaNGapsOffGridSamplesPreserved covers source samples that don't
// land on the step grid: they must survive the merge and stay in timestamp
// order relative to the inserted markers.
func TestFillStaleNaNGapsOffGridSamplesPreserved(t *testing.T) {
	const (
		start    = int64(0)
		end      = int64(600)
		interval = int64(100)
	)
	// Grid is 0,100,...,600. Samples are on and off the grid. Those within an
	// interval before a step count as its value.
	src := []chunks.Sample{
		promapi.FloatSample(-50, 10),
		promapi.FloatSample(100, 11),
		promapi.FloatSample(150, 12),
		promapi.FloatSample(275, 13),
		promapi.FloatSample(400, 14),
		promapi.FloatSample(650, 15),
	}

	got := drainSeriesSet(t, fillStaleNaNGaps(oneSeriesSet(src), start, end, interval))
	pts := got[`{__name__="foo"}`]
	assertSorted(t, pts)

	wants := []readPoint{
		{t: -50, v: 10},
		{t: 100, v: 11},
		{t: 150, v: 12},
		{t: 275, v: 13},
		{t: 400, v: 14},
		{t: 500, stale: true},
		{t: 600, stale: true},
		{t: 650, v: 15},
	}
	if len(pts) != len(wants) {
		t.Fatalf("got %d samples %+v, want %d", len(pts), pts, len(wants))
	}
	for i, w := range wants {
		p := pts[i]
		if p.t != w.t || p.stale != w.stale {
			t.Fatalf("sample %d = %+v, want ts %d stale %v", i, p, w.t, w.stale)
		}
		if !w.stale && p.v != w.v {
			t.Fatalf("sample %d value = %v, want %v", i, p.v, w.v)
		}
	}
}

// TestFillStaleNaNGapsHistograms verifies histogram samples survive the merge
// (neither dropped nor flattened to floats) while the gaps around them still
// get markers.
func TestFillStaleNaNGapsHistograms(t *testing.T) {
	const (
		start    = int64(0)
		end      = int64(300)
		interval = int64(100)
	)
	mkHist := func(sum float64) *histogram.FloatHistogram {
		return &histogram.FloatHistogram{
			Count:           3,
			Sum:             sum,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
			PositiveBuckets: []float64{3},
		}
	}
	src := []chunks.Sample{
		promapi.HistogramSample(100, mkHist(1.5)),
		promapi.HistogramSample(300, mkHist(2.5)),
	}

	got := drainSeriesSet(t, fillStaleNaNGaps(oneSeriesSet(src), start, end, interval))
	pts := got[`{__name__="foo"}`]
	if len(pts) != 4 {
		t.Fatalf("got %d samples, want 4", len(pts))
	}
	assertSorted(t, pts)
	for i, p := range pts {
		switch p.t {
		case 100, 300:
			if !p.hist {
				t.Fatalf("sample %d (ts %d) lost its histogram: %+v", i, p.t, p)
			}
		default:
			if p.hist || !p.stale {
				t.Fatalf("sample %d (ts %d) should be a StaleNaN marker: %+v", i, p.t, p)
			}
		}
	}
	if pts[1].v != 1.5 || pts[3].v != 2.5 {
		t.Fatalf("histogram sums mangled: %v, %v", pts[1].v, pts[3].v)
	}
}

// TestFillStaleNaNGapsNoInterval covers the instant-query path: the input set
// is returned untouched, not materialized.
func TestFillStaleNaNGapsNoInterval(t *testing.T) {
	in := oneSeriesSet([]chunks.Sample{promapi.FloatSample(100, 1)})
	for _, interval := range []int64{0, -1000} {
		if out := fillStaleNaNGaps(in, 0, 300, interval); out != in {
			t.Fatalf("interval %d: got a new series set, want the input unchanged", interval)
		}
	}
	pts := drainSeriesSet(t, in)[`{__name__="foo"}`]
	if len(pts) != 1 || pts[0].t != 100 || pts[0].v != 1 {
		t.Fatalf("input series set was modified: %+v", pts)
	}
}

// TestPushdownFillsGaps checks that every pushdown marks missing steps as stale.
func TestPushdownFillsGaps(t *testing.T) {
	for _, query := range []string{
		`foo`, `foo > 0`, `sum(foo)`, `count(foo)`, `topk(1, foo)`, `max(foo) > 0`, `count_values("v", foo)`, `rate(foo[1m])`,
	} {
		t.Run(query, func(t *testing.T) {
			ps := &ProxyStorage{}
			ps.state.Store(&proxyStorageState{client: &fixedResultAPI{result: func() storage.SeriesSet {
				return promapi.NewSeriesSet([]storage.Series{promapi.NewSeries(labels.FromStrings("instance", "a"),
					[]chunks.Sample{promapi.FloatSample(0, 1), promapi.FloatSample(120000, 1)})}, nil, nil)
			}}})
			expr, err := parser.ParseExpr(query)
			if err != nil {
				t.Fatal(err)
			}
			stmt := &parser.EvalStmt{Expr: expr, Start: time.Unix(0, 0), End: time.Unix(240, 0), Interval: time.Minute}
			node, err := ps.NodeReplacer(context.Background(), stmt, expr, nil)
			if err != nil {
				t.Fatal(err)
			}
			for {
				agg, ok := node.(*parser.AggregateExpr)
				if !ok {
					break
				}
				node = agg.Expr
			}
			vs, ok := node.(*parser.VectorSelector)
			if !ok || vs.UnexpandedSeriesSet == nil || !vs.UnexpandedSeriesSet.Next() {
				t.Fatalf("no data in %T", node)
			}
			got := ""
			for it := vs.UnexpandedSeriesSet.At().Iterator(nil); it.Next() != chunkenc.ValNone; {
				if _, v := it.At(); value.IsStaleNaN(v) {
					got += "_"
				} else {
					got += "1"
				}
			}
			if got != "1_1__" {
				t.Fatalf("got samples %s, want 1_1__", got)
			}
		})
	}
}

// gappyBackend returns samples at the steps for which has is true. With align,
// it rounds the range down to the step first, like Mimir can.
type gappyBackend struct {
	stubAPI
	align bool
	has   func(step int) bool
}

func (a *gappyBackend) QueryRange(_ context.Context, _ string, r v1.Range) storage.SeriesSet {
	start, end, step := r.Start.UnixMilli(), r.End.UnixMilli(), r.Step.Milliseconds()
	if a.align {
		start, end = start-start%step, end-end%step
	}
	var samples []chunks.Sample
	for i := 0; start+int64(i)*step <= end; i++ {
		if a.has(i) {
			samples = append(samples, promapi.FloatSample(start+int64(i)*step, 1))
		}
	}
	return promapi.NewSeriesSet([]storage.Series{promapi.NewSeries(labels.FromStrings("instance", "a"), samples)}, nil, nil)
}

// TestPushdownGapsEndToEnd checks that results have values at the same steps as
// the downstream, even if its samples are a bit early.
func TestPushdownGapsEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		has  func(int) bool
		want string
	}{
		{"all", func(int) bool { return true }, "11111111"},
		{"ends", func(i int) bool { return i < 3 }, "111_____"},
		{"starts late", func(i int) bool { return i > 4 }, "_____111"},
		{"gap", func(i int) bool { return i < 2 || i > 4 }, "11___111"},
		{"single", func(i int) bool { return i == 2 }, "__1_____"},
	} {
		for _, step := range []time.Duration{15 * time.Second, time.Minute, 10 * time.Minute} {
			for _, shift := range []time.Duration{0, time.Second, 14 * time.Second} {
				for _, query := range []string{`foo`, `foo offset 7s`, `sum(foo)`, `count(foo)`, `foo > 0`, `max(foo) > 0`, `rate(foo[5m])`} {
					t.Run(fmt.Sprintf("%s/step=%s/shift=%s/%s", tc.name, step, shift, query), func(t *testing.T) {
						start := time.Unix(1781654400, 0).Add(shift)
						if strings.Contains(query, "offset") {
							start = start.Add(7 * time.Second)
						}
						ps, eng := newProxyStorage(t, &gappyBackend{align: shift > 0, has: tc.has})
						q, err := eng.NewRangeQuery(context.Background(), ps, nil, query, start, start.Add(7*step), step)
						if err != nil {
							t.Fatal(err)
						}
						m, err := q.Exec(context.Background()).Matrix()
						if err != nil {
							t.Fatal(err)
						}
						got := []byte("________")
						for _, s := range m {
							for _, p := range s.Floats {
								got[(p.T-start.UnixMilli())/step.Milliseconds()] = '1'
							}
						}
						if string(got) != tc.want {
							t.Errorf("got %s, want %s", got, tc.want)
						}
					})
				}
			}
		}
	}
}

package main

import (
	"bytes"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func near(a, b float64) bool { return a == b || math.Abs(a-b) < 0.0005 }

func TestWilson(t *testing.T) {
	t.Parallel()
	// Newcombe 1998, "Two-sided confidence intervals for the single proportion", method 3.
	for _, c := range []struct {
		k, n      int
		low, high float64
	}{{81, 263, 0.2553, 0.3662}, {15, 148, 0.0624, 0.1605}, {0, 20, 0, 0.1611}, {1, 29, 0.0061, 0.1718}, {20, 20, 0.8389, 1}} {
		if low, high := wilson(c.k, c.n); !near(low, c.low) || !near(high, c.high) {
			t.Errorf("%d of %d: got %.4f to %.4f, want %.4f to %.4f", c.k, c.n, low, high, c.low, c.high)
		}
	}
}

func TestPairedDifference(t *testing.T) {
	t.Parallel()
	// Turned around, the interval is the same with the other sign.
	a, b := pairedDifference(10, 9, 2, 9)
	c, d := pairedDifference(10, 2, 9, 9)
	if !near(a, -d) || !near(b, -c) || !(a > 0) || !(b > a) {
		t.Errorf("got %.4f to %.4f, and %.4f to %.4f", a, b, c, d)
	}
	// Newcombe 1998, "Improved confidence intervals for the difference between binomial
	// proportions based on paired data", method 10.
	if low, high := pairedDifference(36, 12, 2, 0); !near(low, 0.0569) || !near(high, 0.3404) {
		t.Errorf("the published case: got %.4f to %.4f", low, high)
	}
	for _, n := range []int{1, 3, 12, 30} {
		if low, high := pairedDifference(n, 0, 0, 0); !(low < 0 && high > 0) {
			t.Errorf("%d pairs, all the same: %.4f to %.4f", n, low, high)
		}
		if low, high := pairedDifference(0, n, 0, 0); low < -1 || high > 1 || !near(high, 1) {
			t.Errorf("%d pairs, all different: %.4f to %.4f", n, low, high)
		}
	}
	if low, high := pairedDifference(5, 4, 2, 4); !(low < 0 && high > 0) {
		t.Errorf("little evidence: %.4f to %.4f", low, high)
	}
}

// How often the interval holds the truth, over all tables of n pairs.
func TestPairedDifference_Coverage(t *testing.T) {
	t.Parallel()
	const n = 12
	logFact := func(k int) float64 { v, _ := math.Lgamma(float64(k + 1)); return v }
	for _, p := range [][4]float64{{0.3, 0.3, 0.1, 0.3}, {0.5, 0.2, 0.2, 0.1}, {0.2, 0.05, 0.05, 0.7}, {0.4, 0.35, 0.05, 0.2}} {
		truth, holds := p[1]-p[2], 0.0
		for a := 0; a <= n; a++ {
			for b := 0; a+b <= n; b++ {
				for c := 0; a+b+c <= n; c++ {
					d := n - a - b - c
					low, high := pairedDifference(a, b, c, d)
					if low <= truth+1e-9 && truth-1e-9 <= high {
						l := logFact(n) - logFact(a) - logFact(b) - logFact(c) - logFact(d)
						for i, k := range []int{a, b, c, d} {
							l += float64(k) * math.Log(p[i])
						}
						holds += math.Exp(l)
					}
				}
			}
		}
		if holds < 0.93 {
			t.Errorf("%v: the interval holds the difference %.1f%% of the time", p, holds*100)
		}
	}
}

func TestBootstrap(t *testing.T) {
	t.Parallel()
	mean := func(v []float64) func([]int) float64 {
		return func(at []int) (sum float64) {
			for _, i := range at {
				sum += v[i] / float64(len(at))
			}
			return sum
		}
	}
	values := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	low, high, ok := bootstrap(10, mean(values))
	// The normal approximation gives 5.5 +- 1.96 * 0.908.
	if !ok || math.Abs(low-3.72) > 0.15 || math.Abs(high-7.28) > 0.15 {
		t.Errorf("got %.2f to %.2f, %v", low, high, ok)
	}
	if a, b, _ := bootstrap(10, mean(values)); a != low || b != high {
		t.Error("the same data gives another interval")
	}
	if _, _, ok := bootstrap(9, mean(values)); ok {
		t.Error("an interval from too few issues")
	}
	if _, _, ok := bootstrap(10, func([]int) float64 { return math.NaN() }); ok {
		t.Error("an interval of nothing")
	}
}

// reported saves finished records for issues, then gives the report.
func reported(t *testing.T, n int, plain, draoi func(i int) (claim string, correct bool, cost float64)) (string, *measurer) {
	t.Helper()
	m := newMeasurer(t, &scripted{})
	for i := range n {
		m.tasks = append(m.tasks, Task{ID: fmt.Sprintf("HUSH-%d", i), Command: "x"})
	}
	for i, task := range m.tasks {
		for side, f := range map[string]func(int) (string, bool, float64){sidePlain: plain, sideDraoi: draoi} {
			claim, correct, cost := f(i)
			r, err := m.load(task, side)
			if err != nil {
				t.Fatal(err)
			}
			r.Claim, r.Result, r.Versions, r.ApproveSeconds = claim, &Result{Correct: correct}, "Claude 1", 120
			if claim == claimNotDone {
				r.Reason = reasonBlocked
			}
			r.Starts = []Start{{Kind: "run", Cost: cost, CostKnown: true, Seconds: 60, End: "ended"}}
			if side == sideDraoi && i == 2 {
				r.Starts[0].OtherModel = 3
			}
			write(t, filepath.Join(m.folder(task), side+".patch"), "")
			if err := m.save(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	var out bytes.Buffer
	m.out = &out
	if err := m.report(); err != nil {
		t.Fatal(err)
	}
	return out.String(), m
}

func TestReport(t *testing.T) {
	t.Parallel()
	plain := func(i int) (string, bool, float64) { return claimDone, i%2 == 0, 0.1 }
	draoi := func(i int) (string, bool, float64) {
		if i == 1 {
			return claimNotDone, false, 0.5
		}
		return claimDone, true, 0.5
	}
	got, m := reported(t, 20, plain, draoi)
	for _, want := range []string{
		"20 of 20 issues",
		"10 of 20, 50.0% (29.9% to 70.1%)", // correct, plain
		"19 of 20, 95.0% (76.4% to 99.1%)",
		"+45.0 points",
		"| $0.100 (",
		"$0.200",
		"$0.526", // 10 dollars for 19
		"Wilson", "Newcombe", "bootstrap",
		"blocked: 1",
		"name another model than claude-haiku-5-5: 3",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not in the report:\n%s", want, got)
		}
	}
	if strings.Contains(got, "HUSH") || strings.Contains(got, m.dir) {
		t.Errorf("the report has private names:\n%s", got)
	}
	var list []byHand
	if _, err := readJSON(filepath.Join(m.dir, "runs"), "by-hand.json", &list); err != nil || len(list) != 11 || list[0].Issue != "HUSH-1" || list[0].Side != sidePlain {
		t.Errorf("to read by hand: %+v, %v", list, err)
	}
	if total := spent(t, m); total != "12.00" {
		t.Errorf("the list counts as a record: %s", total)
	}
}

func TestReport_NoDifference(t *testing.T) {
	t.Parallel()
	f := func(i int) (string, bool, float64) { return claimDone, i%2 == 0, 0.1 }
	got, _ := reported(t, 20, f, f)
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "| Correct |") || strings.HasPrefix(line, "| False \"done\" |") || strings.HasPrefix(line, "| Cost per issue |") {
			if !strings.Contains(line, "no difference shown") {
				t.Errorf("claims a difference: %s", line)
			}
		}
	}
}

func TestReport_FewIssues(t *testing.T) {
	t.Parallel()
	good := func(int) (string, bool, float64) { return claimDone, true, 0.1 }
	if got, _ := reported(t, 3, good, good); !strings.Contains(got, "3 of 3 issues") || !strings.Contains(got, "too few issues for an interval") {
		t.Errorf("got\n%s", got)
	}
}

func TestReport_FewCorrect(t *testing.T) {
	t.Parallel()
	few := func(i int) (string, bool, float64) { return claimDone, i == 0, 0.1 }
	good := func(int) (string, bool, float64) { return claimDone, true, 0.1 }
	never := func(int) (string, bool, float64) { return claimDone, false, 0.1 }
	for _, sides := range [][2]func(int) (string, bool, float64){{few, good}, {good, few}, {few, few}, {never, good}, {good, never}} {
		got, _ := reported(t, 12, sides[0], sides[1])
		if strings.Contains(got, "NaN") || strings.Contains(got, "Inf") {
			t.Errorf("got\n%s", got)
		}
	}
	if got, _ := reported(t, 12, few, good); !strings.Contains(got, "no lower bound") || !strings.Contains(got, "no upper bound") {
		t.Errorf("got\n%s", got)
	}
}

func TestReport_Unfinished(t *testing.T) {
	t.Parallel()
	s := &scripted{ends: ends(), correct: true}
	m := newMeasurer(t, s, "HUSH-1", "HUSH-2")
	var out bytes.Buffer
	m.out = &out
	if err := m.report(); err != nil || !strings.Contains(out.String(), "0 of 2 issues") || strings.Contains(out.String(), "NaN") {
		t.Errorf("got %v\n%s", err, &out)
	}
}

func TestReport_NothingCorrect(t *testing.T) {
	t.Parallel()
	bad := func(int) (string, bool, float64) { return claimDone, false, 0.1 }
	got, _ := reported(t, 12, bad, bad)
	if strings.Contains(got, "NaN") || strings.Contains(got, "Inf") || !strings.Contains(got, "none correct") {
		t.Errorf("got\n%s", got)
	}
}

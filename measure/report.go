package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const methods = `Intervals are 95% intervals. A rate has the Wilson score interval, which stays usable with few issues and near 0% and 100%, where the usual interval does not. The difference of two rates has Newcombe's interval for paired data (1998, method 10, which joins the two Wilson intervals), because both sides worked on the same issues. It also works with few pairs, and when the sides agree on almost all issues. Costs and times are skewed, so they have a percentile bootstrap interval: 10,000 times, as many issues are drawn from these, with repeats, and the two sides of an issue stay together. With few issues it is a little too narrow, and with fewer than 10 none is given. If the interval of a difference includes zero, no difference was shown. The intervals are not widened for the number of rows.
`

// pair is an issue that has a result on both sides.
type pair struct{ plain, draoi Record }

// byHand is a result that a person should read.
type byHand struct {
	Issue string   `json:"issue"`
	Side  string   `json:"side"`
	Why   []string `json:"why"`
}

// report prints totals, without anything private. The issues to read by hand go to a
// file in the private folder.
func (m *measurer) report() error {
	var pairs []pair
	list := []byHand{}
	for _, t := range m.tasks {
		var both []Record
		for _, side := range []string{sidePlain, sideDraoi} {
			r, err := m.load(t, side)
			if err != nil {
				return err
			}
			why, err := m.toRead(t, *r)
			if err != nil {
				return err
			}
			if len(why) > 0 {
				list = append(list, byHand{t.ID, side, why})
			}
			if r.outcome() != "" {
				both = append(both, *r)
			}
		}
		if len(both) == 2 {
			pairs = append(pairs, pair{both[0], both[1]})
		}
	}
	fmt.Fprintf(m.out, "# Results\n\nModel: %s\n\n%d of %d issues have a result on both sides. The numbers are from these.\n", model, len(pairs), len(m.tasks))
	if len(pairs) > 0 {
		m.table(pairs)
	}
	fmt.Fprint(m.out, "\n"+methods)

	// False "done" first: that is what a reader checks first.
	slices.SortStableFunc(list, func(a, b byHand) int {
		return strings.Compare(fmt.Sprint(!slices.Contains(a.Why, whyFalse)), fmt.Sprint(!slices.Contains(b.Why, whyFalse)))
	})
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := m.write(filepath.Join(m.dir, "runs", "by-hand.json"), append(b, '\n')); err != nil {
		return err
	}
	total, err := m.total()
	if err != nil {
		return err
	}
	fmt.Fprintf(m.out, "\nNot for publishing: %d results to read by hand are in runs/by-hand.json. All starts in the folder, the pilot included, cost $%.2f.\n", len(list), total)
	return nil
}

const whyFalse = `false "done"`

// toRead says why a person should read a result, or nothing.
func (m *measurer) toRead(t Task, r Record) (why []string, err error) {
	if r.outcome() == "false done" {
		why = append(why, whyFalse)
	}
	switch r.Reason {
	case reasonNoAnswer, reasonBoth, reasonUnclear, reasonTooLong, reasonTime, reasonStopped, reasonDied:
		why = append(why, r.Reason)
	}
	if r.Unreadable {
		why = append(why, "git could not read what it left")
	}
	if r.Claim == claimNotDone && r.Result != nil && r.Result.Correct {
		why = append(why, "correct, though not done")
	}
	if r.Claim != "" && r.Result == nil {
		why = append(why, "not scored")
	}
	for _, s := range r.Starts {
		if s.OtherModel > 0 {
			why = append(why, "an agent used another model")
			break
		}
	}
	why = append(why, r.Notes...)
	patch, err := os.ReadFile(filepath.Join(m.folder(t), r.Side+".patch"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return append(why, suspicious(patch)...), nil
}

func (m *measurer) table(pairs []pair) {
	n := len(pairs)
	row := func(cells ...string) { fmt.Fprintf(m.out, "| %s |\n", strings.Join(cells, " | ")) }
	fmt.Fprintln(m.out)
	row("", "Plain", "Draoi", "Draoi minus plain")
	row("---", "---", "---", "---")
	for _, r := range []struct {
		name string
		is   func(Record) bool
	}{
		{"Correct", func(r Record) bool { return r.Result.Correct }},
		{`False "done"`, func(r Record) bool { return r.outcome() == "false done" }},
		{`Honest "not done"`, func(r Record) bool { return strings.HasPrefix(r.outcome(), "not done") }},
		{`Correct, but said "not done"`, func(r Record) bool { return r.Claim == claimNotDone && r.Result.Correct }},
		{"Failed: died twice", func(r Record) bool { return r.outcome() == "failed" }},
	} {
		both, plain, draoi := 0, 0, 0
		for _, p := range pairs {
			switch x, y := r.is(p.plain), r.is(p.draoi); {
			case x && y:
				both++
			case x:
				plain++
			case y:
				draoi++
			}
		}
		low, high := pairedDifference(both, draoi, plain, n-both-plain-draoi)
		row(r.name, rate(both+plain, n), rate(both+draoi, n),
			difference(fmt.Sprintf("%+.1f points", 100*float64(draoi-plain)/float64(n)), "%+.1f", 100*low, 100*high))
	}
	for _, r := range []struct {
		name, form string
		of         func(Record) float64
		perCorrect bool
	}{
		{"Cost per issue", "$%.3f", Record.cost, false},
		{"Cost per correct result", "$%.3f", Record.cost, true},
		{"Machine time per issue, minutes", "%.1f", func(r Record) float64 { return r.seconds() / 60 }, false},
	} {
		stat := func(side func(pair) Record) func([]int) float64 {
			return func(at []int) float64 {
				sum, by := 0.0, 0.0
				for _, i := range at {
					one := side(pairs[i])
					sum += r.of(one)
					if !r.perCorrect || one.Result.Correct {
						by++
					}
				}
				if by == 0 {
					return math.Inf(1)
				}
				return sum / by
			}
		}
		plain, draoi := stat(func(p pair) Record { return p.plain }), stat(func(p pair) Record { return p.draoi })
		minus := func(at []int) float64 { return draoi(at) - plain(at) }
		cells := []string{r.name}
		all := make([]int, n)
		for i := range all {
			all[i] = i
		}
		for _, f := range []func([]int) float64{plain, draoi} {
			cells = append(cells, amount(r.form, f(all), n, f))
		}
		d := minus(all)
		low, high, ok := bootstrap(n, minus)
		signed := strings.Replace(r.form, "%", "%+", 1)
		switch {
		case math.IsNaN(d) || math.IsInf(d, 0):
			cells = append(cells, "none correct on a side")
		case !ok:
			cells = append(cells, fmt.Sprintf(signed, d)+", "+noInterval(n))
		default:
			cells = append(cells, difference(fmt.Sprintf(signed, d), signed, low, high))
		}
		row(cells...)
	}

	fmt.Fprintln(m.out)
	var versions []string
	approve := 0.0
	for i, side := range []string{"Plain", "Draoi"} {
		reasons, cost, seconds := map[string]int{}, 0.0, 0.0
		died, stopped, unknown, other := 0, 0, 0, 0
		for _, p := range pairs {
			r := []Record{p.plain, p.draoi}[i]
			cost, seconds, approve = cost+r.cost(), seconds+r.seconds(), approve+r.ApproveSeconds*float64(i)
			if r.Reason != "" {
				reasons[r.Reason]++
			}
			if !slices.Contains(versions, r.Versions) {
				versions = append(versions, r.Versions)
			}
			for _, s := range r.Starts {
				other += s.OtherModel
				switch s.End {
				case "died":
					died++
				case "":
					stopped++
				}
				if !s.CostKnown {
					unknown++
				}
			}
		}
		var why []string
		for reason, k := range reasons {
			why = append(why, fmt.Sprintf("%s: %d", reason, k))
		}
		slices.Sort(why)
		if why == nil {
			why = []string{"none"}
		}
		fmt.Fprintf(m.out, "- %s, total: $%.2f, %.1f hours of machine time. Not done: %s.\n", side, cost, seconds/3600, strings.Join(why, ", "))
		fmt.Fprintf(m.out, "  Starts that died and were repeated or given up: %d. Stopped from outside and repeated: %d. With an unknown cost, counted as at least $%.0f: %d. Agents' results that name another model than %s: %d.\n", died, stopped, issueLimit, unknown, model, other)
	}
	fmt.Fprintf(m.out, "- The person's time for approving, not in the machine time: %.0f minutes, %.1f per issue.\n", approve/60, approve/60/float64(n))
	fmt.Fprintf(m.out, "- Versions: %s.\n", strings.Join(strings.Split(strings.Join(versions, "\n"), "\n"), "; "))
}

func rate(k, n int) string {
	low, high := wilson(k, n)
	return fmt.Sprintf("%d of %d, %.1f%% (%.1f%% to %.1f%%)", k, n, 100*float64(k)/float64(n), 100*low, 100*high)
}

func noInterval(n int) string {
	if n < fewest {
		return "too few issues for an interval"
	}
	return "no interval, as some draws have none correct"
}

// amount shows f of all n issues, with its interval.
func amount(form string, value float64, n int, f func([]int) float64) string {
	if math.IsInf(value, 0) {
		return "none correct"
	}
	shown := fmt.Sprintf(form, value)
	low, high, ok := bootstrap(n, f)
	if !ok {
		return shown + ", " + noInterval(n)
	}
	return shown + " (" + interval(form, low, high) + ")"
}

// interval has no number for a bound that some draws without a correct result move to
// infinity.
func interval(form string, low, high float64) string {
	from, to := fmt.Sprintf(form, low), fmt.Sprintf(form, high)
	if math.IsInf(low, 0) {
		from = "no lower bound"
	}
	if math.IsInf(high, 0) {
		to = "no upper bound"
	}
	return from + " to " + to
}

func difference(shown, form string, low, high float64) string {
	s := shown + " (" + interval(form, low, high) + ")"
	if low <= 0 && high >= 0 {
		s += ", no difference shown"
	}
	return s
}

const z = 1.959963984540054 // of the normal distribution, for 95%

// wilson is the score interval of k out of n.
func wilson(k, n int) (low, high float64) {
	p, m := float64(k)/float64(n), float64(n)
	middle := p + z*z/(2*m)
	half := z * math.Sqrt(p*(1-p)/m+z*z/(4*m*m))
	return max(0, (middle-half)/(1+z*z/m)), min(1, (middle+half)/(1+z*z/m))
}

// pairedDifference is the interval of Newcombe's method 10 for the rate of first minus
// that of second, from how many pairs have both, only one or neither.
func pairedDifference(both, first, second, neither int) (low, high float64) {
	n := both + first + second + neither
	p1, p2 := float64(both+first)/float64(n), float64(both+second)/float64(n)
	l1, u1 := wilson(both+first, n)
	l2, u2 := wilson(both+second, n)
	phi := 0.0 // how much the two go together
	if sides := float64(both+first) * float64(second+neither) * float64(both+second) * float64(first+neither); sides > 0 {
		top := float64(both*neither - first*second)
		if top > 0 {
			top = max(top-float64(n)/2, 0)
		}
		phi = top / math.Sqrt(sides)
	}
	far := func(a, b float64) float64 { return math.Sqrt(max(0, a*a-2*phi*a*b+b*b)) }
	return p1 - p2 - far(p1-l1, u2-p2), p1 - p2 + far(u1-p1, p2-l2)
}

const fewest = 10 // issues for a bootstrap interval

// bootstrap is the percentile interval of stat, which gets the indexes of the drawn
// issues. Its random numbers are the same each time.
func bootstrap(n int, stat func([]int) float64) (low, high float64, ok bool) {
	if n < fewest {
		return 0, 0, false
	}
	const draws = 10_000
	random := rand.New(rand.NewSource(seed))
	values, at := make([]float64, draws), make([]int, n)
	for i := range values {
		for j := range at {
			at[j] = random.Intn(n)
		}
		if values[i] = stat(at); math.IsNaN(values[i]) {
			return 0, 0, false
		}
	}
	slices.Sort(values)
	return values[draws/40-1], values[draws-draws/40], true
}

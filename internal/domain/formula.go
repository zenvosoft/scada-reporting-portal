package domain

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Functions names the calculations of a formula and what they need.
var Functions = []struct {
	Name, Does string
	Kinds      []string
}{
	{"avg", "average, weighted by time", []string{Analog, Rate}},
	{"min", "lowest value", []string{Analog, Rate}},
	{"max", "highest value", []string{Analog, Rate}},
	{"last", "last reading of the shift", []string{Analog, Rate, Meter, State}},
	{"total", "quantity: from a meter, or a rate added up over time", []string{Rate, Meter}},
	{"hours", "hours switched on", []string{State}},
	{"starts", "number of times it switched on", []string{State}},
	{"above", "hours above a limit, as in above(TEMP, 80)", []string{Analog, Rate}},
	{"below", "hours below a limit, as in below(LEVEL, 20)", []string{Analog, Rate}},
	{"coverage", "percent of the shift with usable readings", []string{Analog, Rate, Meter, State}},
}

// node is one part of a parsed formula.
type node struct {
	op     byte // '#' number, 'f' function, 'l' line, or + - * /, '~' minus sign
	num    float64
	fn     string
	name   string // signal or line
	limit  float64
	at     int
	args   [2]*node
	signal Signal // filled in by bind
}

// parser reads formulas such as total(KWH) / [WATER] * 1000.
type parser struct {
	text  string
	at    int
	depth int
}

func parseFormula(text string) (*node, error) {
	p := &parser{text: text}
	n, err := p.sum()
	if err == nil && p.skip() < len(text) {
		err = p.wrong("an operator such as + - * / is missing")
	}
	return n, err
}

func (p *parser) wrong(what string) error {
	return fmt.Errorf("position %d: %s", p.at+1, what)
}

func (p *parser) skip() int {
	for p.at < len(p.text) && p.text[p.at] == ' ' {
		p.at++
	}
	return p.at
}

// take moves past c when it comes next.
func (p *parser) take(c byte) bool {
	if p.skip() < len(p.text) && p.text[p.at] == c {
		p.at++
		return true
	}
	return false
}

func (p *parser) binary(next func() (*node, error), ops string) (*node, error) {
	left, err := next()
	for err == nil && p.skip() < len(p.text) && strings.IndexByte(ops, p.text[p.at]) >= 0 {
		op := p.text[p.at]
		p.at++
		var right *node
		right, err = next()
		left = &node{op: op, args: [2]*node{left, right}}
	}
	return left, err
}

func (p *parser) sum() (*node, error) { return p.binary(p.product, "+-") }

func (p *parser) product() (*node, error) { return p.binary(p.part, "*/") }

func (p *parser) part() (*node, error) {
	if p.depth++; p.depth > 50 {
		return nil, p.wrong("the formula is nested too deeply")
	}
	defer func() { p.depth-- }()
	switch {
	case p.take('-'):
		n, err := p.part()
		return &node{op: '~', args: [2]*node{n}}, err
	case p.take('('):
		n, err := p.sum()
		if err == nil && !p.take(')') {
			err = p.wrong("a closing bracket ) is missing")
		}
		return n, err
	case p.take('['):
		end := strings.IndexByte(p.text[p.at:], ']')
		if end < 1 {
			return nil, p.wrong("write the code of another line in square brackets, such as [WATER]")
		}
		n := &node{op: 'l', name: strings.ToUpper(strings.TrimSpace(p.text[p.at : p.at+end])), at: p.at}
		p.at += end + 1
		return n, nil
	}
	start := p.at
	word := p.word()
	if word == "" {
		return nil, p.wrong("a number, a function or a line is missing")
	}
	if v, err := strconv.ParseFloat(word, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
		return &node{op: '#', num: v}, nil
	}
	n := &node{op: 'f', fn: strings.ToLower(word), at: start}
	if !p.take('(') {
		p.at = start
		return nil, p.wrong(fmt.Sprintf("%q is not a number. Write a function such as avg(%s), or [%s] for another line", word, word, word))
	}
	if p.take('"') {
		end := strings.IndexByte(p.text[p.at:], '"')
		if end < 0 {
			return nil, p.wrong("the closing quotation mark is missing")
		}
		n.name = p.text[p.at : p.at+end]
		p.at += end + 1
	} else {
		n.name = p.word()
	}
	if n.name == "" {
		return nil, p.wrong("the name of a signal is missing")
	}
	limited := n.fn == "above" || n.fn == "below"
	if limited {
		if !p.take(',') {
			return nil, p.wrong(n.fn + " needs a limit, such as " + n.fn + "(" + n.name + ", 80)")
		}
		minus := p.take('-')
		v, err := strconv.ParseFloat(p.word(), 64)
		if err != nil {
			return nil, p.wrong("the limit must be a number")
		}
		if n.limit = v; minus {
			n.limit = -v
		}
	}
	if !p.take(')') {
		return nil, p.wrong("a closing bracket ) is missing. Put signal names with other characters than letters, digits, dots and _ in quotation marks")
	}
	return n, nil
}

// word reads letters, digits, dots and underscores.
func (p *parser) word() string {
	p.skip()
	start := p.at
	for p.at < len(p.text) {
		c := p.text[p.at]
		if c == '_' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 {
			p.at++
			continue
		}
		break
	}
	return p.text[start:p.at]
}

// bind connects the names of a formula with signals and earlier lines.
func (n *node) bind(signals map[string]Signal, lines map[string]bool) error {
	if n == nil {
		return nil
	}
	switch n.op {
	case 'l':
		if !lines[n.name] {
			return fmt.Errorf("position %d: there is no line %s before this one", n.at+1, n.name)
		}
	case 'f':
		known := false
		for _, f := range Functions {
			if f.Name != n.fn {
				continue
			}
			known = true
			sig, ok := signals[strings.ToLower(n.name)]
			if !ok {
				return fmt.Errorf("there is no signal in use with the name %s", n.name)
			}
			if !strings.Contains(strings.Join(f.Kinds, " "), sig.Kind) {
				return fmt.Errorf("%s does not fit %s, which is set up as: %s", n.fn, sig.Name, strings.ToLower(sig.KindText()))
			}
			n.signal = sig
		}
		if !known {
			return fmt.Errorf("position %d: there is no function %s", n.at+1, n.fn)
		}
	}
	if err := n.args[0].bind(signals, lines); err != nil {
		return err
	}
	return n.args[1].bind(signals, lines)
}

// figures are the results of one signal in one period.
type figures struct {
	sum, valid, on, above, below float64 // seconds, and value x seconds
	low, high, last, total       float64
	starts                       int
	any, pair                    bool // a usable reading, a pair for the meter
}

// stamped is a reading with its time.
type stamped struct {
	at  time.Time
	v   float64
	bad bool
}

// work calculates everything about a signal between two times. A reading is
// valid until the next one, but at most for the longest gap of the signal.
// points must be in the order of time and may begin before from.
func work(sig Signal, points []stamped, from, to time.Time, limit float64) figures {
	var f figures
	gap := time.Duration(sig.MaxGap) * time.Minute
	var before *stamped // the last usable reading
	for i := range points {
		p := &points[i]
		if !p.at.Before(to) {
			break
		}
		if p.bad {
			continue // the reading before it has already ended at this one
		}
		inside := !p.at.Before(from)
		if inside && before != nil {
			if step := p.v - before.v; step >= 0 {
				f.total += step
			} else if sig.Rollover > 0 && before.v > sig.Rollover*0.9 && before.v <= sig.Rollover {
				f.total += sig.Rollover - before.v + p.v
			} else {
				f.total += p.v // the meter was set to 0 or replaced
			}
			f.pair = true
			if before.v == 0 && p.v != 0 {
				f.starts++
			}
		}
		before = p
		a, b := p.at, p.at.Add(gap)
		if a.Before(from) {
			a = from
		}
		if i+1 < len(points) && points[i+1].at.Before(b) {
			b = points[i+1].at
		}
		if b.After(to) {
			b = to
		}
		if !b.After(a) {
			continue
		}
		s := b.Sub(a).Seconds()
		f.valid += s
		f.sum += p.v * s
		if !f.any || p.v < f.low {
			f.low = p.v
		}
		if !f.any || p.v > f.high {
			f.high = p.v
		}
		f.any, f.last = true, p.v
		if p.v != 0 {
			f.on += s
		}
		if p.v > limit {
			f.above += s
		}
		if p.v < limit {
			f.below += s
		}
	}
	if sig.Kind == Rate {
		f.total, f.pair = f.sum/float64(max(1, sig.Per)), f.any
	}
	return f
}

// answer is the outcome of a formula. coverage is the lowest one of its signals.
type answer struct {
	v        float64
	coverage float64
	err      error
}

var errNoData = errors.New("no usable readings")

// eval calculates a bound formula. lines holds the results of earlier lines.
func (n *node) eval(read func(Signal) []stamped, from, to time.Time, lines map[string]answer) answer {
	switch n.op {
	case '#':
		return answer{v: n.num, coverage: 100}
	case 'l':
		a := lines[n.name]
		if a.err != nil {
			a.err = fmt.Errorf("line %s has no value", n.name)
		}
		return a
	case 'f':
		f := work(n.signal, read(n.signal), from, to, n.limit)
		a := answer{coverage: 0}
		if d := to.Sub(from).Seconds(); d > 0 {
			a.coverage = f.valid / d * 100
		}
		ok := f.any
		switch n.fn {
		case "avg":
			if f.valid > 0 {
				a.v = f.sum / f.valid
			}
		case "min":
			a.v = f.low
		case "max":
			a.v = f.high
		case "last":
			a.v = f.last
		case "total":
			a.v, ok = f.total, f.pair
		case "hours":
			a.v = f.on / 3600
		case "starts":
			a.v = float64(f.starts)
		case "above":
			a.v = f.above / 3600
		case "below":
			a.v = f.below / 3600
		case "coverage":
			a.v, ok = a.coverage, true
		}
		if !ok {
			a.err = fmt.Errorf("%w of %s", errNoData, n.signal.Name)
		}
		return a
	}
	x := n.args[0].eval(read, from, to, lines)
	if n.op == '~' {
		x.v = -x.v
		return x
	}
	y := n.args[1].eval(read, from, to, lines)
	out := answer{coverage: math.Min(x.coverage, y.coverage), err: x.err}
	if out.err == nil {
		out.err = y.err
	}
	if out.err != nil {
		return out
	}
	switch n.op {
	case '+':
		out.v = x.v + y.v
	case '-':
		out.v = x.v - y.v
	case '*':
		out.v = x.v * y.v
	case '/':
		if y.v == 0 {
			out.err = errors.New("division by zero")
			return out
		}
		out.v = x.v / y.v
	}
	if math.IsNaN(out.v) || math.IsInf(out.v, 0) {
		out.v, out.err = 0, errors.New("the result is too large")
	}
	return out
}

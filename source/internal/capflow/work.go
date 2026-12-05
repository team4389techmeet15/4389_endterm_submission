package capflow

// Work accounting. Every walk over a value (deep caps, heap taint, equality, ordering,
// rendering, copying) costs interpreter steps in proportion to the nodes or bytes it
// touches, so MaxSteps bounds total work, not only the number of statements. A walk that
// runs past the budget panics with errBudget, which Exec turns into a LimitError.

// maxOutputBytes bounds everything one interpreter prints.
const maxOutputBytes = 1 << 20

// charge spends n steps and checks cancellation every 1024 steps.
func (in *Interp) charge(n int) {
	if n <= 0 {
		return
	}
	before := in.steps
	in.steps += n
	if in.steps > in.cfg.MaxSteps {
		panic(errBudget)
	}
	if in.ctx != nil && before/1024 != in.steps/1024 && in.ctx.Err() != nil {
		panic(errBudget)
	}
}

// chargeBytes spends one step per 256 bytes produced.
func (in *Interp) chargeBytes(n int) { in.charge(n / 256) }

// deep is DeepCaps charged by the number of distinct nodes visited.
func (in *Interp) deep(v Value) Caps {
	var n int
	c := v.deepCapsN(map[any]bool{}, &n)
	in.charge(n)
	return c
}

// eq is Python == with every visited node charged.
func (in *Interp) eq(a, b Value) bool { return equalB(a, b, &budget{in: in}) }

// ord compares for < with every visited node charged.
func (in *Interp) ord(a, b Value) (int, bool) { return orderB(a, b, &budget{in: in}) }

// countNodes returns the number of distinct containers reachable from vs.
func countNodes(vs ...Value) int {
	seen := map[any]bool{}
	var n int
	for _, v := range vs {
		v.deepCapsN(seen, &n)
	}
	return n
}

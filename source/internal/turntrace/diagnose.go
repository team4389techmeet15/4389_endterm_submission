package turntrace

import (
	"encoding/json"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// classOrder is the order of the signal table of spec Section 5.3.
var classOrder = []string{ClassHarness, ClassProvider, ClassModel, ClassPolicy, ClassTool, ClassUser}

// signal is one signal with the stored tool name and code, before the token rule.
type signal struct {
	step int // 0 for a signal of the whole turn
	// toolStep marks a signal of a tool step; tool is that step's tool, and printed is how
	// the trace prints it.
	toolStep bool
	tool     string
	printed  string
	code     string
	class    string
}

func isModelStep(k store.StepKind) bool { return k == store.StepModel || k == store.StepRepair }

// policyTrace parses a stored trace and passes each of its strings through the token rule
// or its closed list. A trace that does not parse is nil.
func policyTrace(raw string) *turn.PolicyTrace {
	if raw == "" {
		return nil
	}
	var t turn.PolicyTrace
	if json.Unmarshal([]byte(raw), &t) != nil {
		return nil
	}
	t.Gate = closedValue(t.Gate, gates)
	t.Rule = token(t.Rule)
	if s := t.Spec; s != nil {
		s.Reads, s.Egress, s.Effect, s.Spends = token(s.Reads), token(s.Egress), token(s.Effect), token(s.Spends)
	}
	if p := t.Policy; p != nil {
		p.TurnKind, p.Answer, p.Code = token(p.TurnKind), token(p.Answer), token(p.Code)
		for i := range p.Fields {
			f := &p.Fields[i]
			f.Name, f.Role, f.Kind, f.Origin, f.Authority = token(f.Name), token(f.Role), token(f.Kind), token(f.Origin), token(f.Authority)
		}
	}
	return &t
}

// breakReasons returns, for each model step whose request broke the prefix of the request
// before it, the expected reason of the break, or "" for an unexpected one. The request
// before a model step is the previous model step of the turn or, for the first, the last
// request of rows.Prior.
func breakReasons(rows Rows) map[int]string {
	out := map[int]string{}
	inTurn, prevNotice := false, false
	for _, st := range rows.Steps {
		if !isModelStep(st.Kind) {
			continue
		}
		d := rows.StepDiag[st.N]
		if d.PrefixBreakIndex != nil {
			switch p := rows.Prior; {
			case inTurn && prevNotice:
				out[st.N] = BreakBudgetNotice
			case inTurn || p == nil:
				out[st.N] = ""
			case p.BudgetNotice:
				out[st.N] = BreakBudgetNotice
			case p.Tainted:
				out[st.N] = BreakTaintedPrior
			case !turn.ReplaysSteps(p.State, false):
				out[st.N] = BreakUnfinishedPrior
			case p.ConfigHash != rows.Turn.ConfigHash:
				out[st.N] = BreakConfigChanged
			default:
				out[st.N] = ""
			}
		}
		inTurn, prevNotice = true, d.BudgetNotice != nil && *d.BudgetNotice
	}
	return out
}

// signals lists every signal of the turn: the turn's own first, then each step's in step
// order, each in table order. verified is nil without a snapshot.
func signals(rows Rows, traces map[int]*turn.PolicyTrace, reasons map[int]string, verified *bool, cat *catalog) []signal {
	var out []signal
	code := rows.Turn.OutcomeCode
	if harnessCodes[code] {
		out = append(out, signal{code: code, class: ClassHarness})
	}
	if verified != nil && !*verified {
		out = append(out, signal{code: CodeConfigUnverified, class: ClassHarness})
	}
	if code == turn.CodeBudget {
		out = append(out, signal{code: code, class: ClassModel})
	}
	for _, st := range rows.Steps {
		toolStep := st.Kind == store.StepTool
		add := func(code, class string) {
			s := signal{step: st.N, toolStep: toolStep, code: code, class: class}
			if toolStep {
				s.tool, s.printed = st.Tool, cat.stepToolName(st)
			}
			out = append(out, s)
		}
		switch {
		case isModelStep(st.Kind):
			d := rows.StepDiag[st.N]
			if st.Outcome == outcomeError && harnessCodes[st.Code] {
				add(st.Code, ClassHarness)
			}
			if reason, broke := reasons[st.N]; broke && reason == "" {
				add(CodePrefixBreak, ClassHarness)
			}
			if st.Outcome == outcomeError && !harnessCodes[st.Code] {
				add(codeOr(st), ClassProvider)
			}
			if d.RetryCount != nil && *d.RetryCount > 0 {
				add(CodeRetried, ClassProvider)
			}
			if st.Outcome == outcomeMalformed || st.Outcome == outcomeEmpty {
				add(codeOr(st), ClassModel)
			}
			if d.FinishReason == "length" {
				add(CodeFinishLength, ClassModel)
			}
		case toolStep:
			tr := traces[st.N]
			engine := st.Code == turn.CodeInternal || modelCodes[st.Code]
			policy := tr != nil && tr.Gate == turn.GatePolicy ||
				tr == nil && st.Outcome == string(turn.StatusDenied) && decideCodes[st.Code]
			fromTool := tr != nil && tr.Gate == turn.GateTool || tr == nil && !engine && !decideCodes[st.Code]
			switch {
			case st.Code == turn.CodeInternal:
				add(st.Code, ClassHarness)
			case modelCodes[st.Code]:
				add(st.Code, ClassModel)
			case policy:
				add(codeOr(st), ClassPolicy)
			case fromTool && (st.Outcome == string(turn.StatusError) || st.Outcome == string(turn.StatusDenied)):
				add(codeOr(st), ClassTool)
			}
		}
		if st.Outcome == outcomeStopped || st.Outcome == string(turn.StatusDeclined) {
			add(codeOr(st), ClassUser)
		}
	}
	return out
}

func codeOr(st store.TurnStep) string {
	if st.Code != "" {
		return st.Code
	}
	return st.Outcome
}

// diagnose builds the Diagnosis and the class of each step's first signal.
func diagnose(rows Rows, sigs []signal) (Diagnosis, map[int]string) {
	d := Diagnosis{Class: ClassNone, Signals: []Signal{}}
	stepClass := map[int]string{}
	seen := map[string]bool{}
	for _, s := range sigs {
		seen[s.class] = true
		out := Signal{Code: token(s.code), Class: s.class}
		if s.step > 0 {
			n := s.step
			out.Step = &n
			if s.toolStep {
				out.Tool = s.printed
			}
			if _, ok := stepClass[n]; !ok {
				stepClass[n] = s.class
			}
			if d.FirstFailureStep == nil || n < *d.FirstFailureStep {
				first := n
				d.FirstFailureStep = &first
			}
		}
		d.Signals = append(d.Signals, out)
	}
	for _, c := range classOrder {
		if seen[c] {
			d.Class = c
			break
		}
	}
	d.Recovery = recovery(rows, sigs)
	return d, stepClass
}

// recovery says what followed the first signal that the model can act on: the first signal
// of a tool step with class model, policy or tool.
func recovery(rows Rows, sigs []signal) string {
	var first *signal
	for i, s := range sigs {
		if s.toolStep && (s.class == ClassModel || s.class == ClassPolicy || s.class == ClassTool) {
			first = &sigs[i]
			break
		}
	}
	if first == nil {
		return ""
	}
	recovered, repeated, budgetEnded := false, false, rows.Turn.OutcomeCode == turn.CodeBudget
	for _, st := range rows.Steps {
		switch {
		case st.Kind == store.StepTool && st.Code == turn.CodeBudgetEnded:
			budgetEnded = true
		case isModelStep(st.Kind):
			if n := rows.StepDiag[st.N].BudgetNotice; n != nil && *n {
				budgetEnded = true
			}
		}
		if st.N <= first.step || st.Kind != store.StepTool || st.Tool != first.tool {
			continue
		}
		// An interactive call that opened its question ran with status ok.
		if st.Outcome == string(turn.StatusOK) || st.Outcome == outcomeAwaiting {
			recovered = true
		}
		if st.Code != "" && st.Code == first.code {
			repeated = true
		}
	}
	switch state := rows.Turn.State; {
	case recovered:
		return RecoveryRecovered
	case repeated:
		return RecoveryRepeated
	case state == store.TurnAnswered || state == store.TurnProposed || state == store.TurnAwaitingUser:
		return RecoveryMovedOn
	case state == store.TurnFailed || budgetEnded:
		return RecoveryStalled
	}
	return ""
}

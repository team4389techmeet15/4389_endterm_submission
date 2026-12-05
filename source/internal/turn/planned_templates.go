package turn

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"accesslayer/internal/capflow"
	"accesslayer/internal/model"
)

// Plan templates (DA-84, Proposed): reviewed programs for the most common requests. A
// small local model only chooses a template and copies its slot values from the user's
// message; it writes no code. Go then checks every slot against its pattern and requires
// the value to appear in the message as a whole word, so a model cannot add a recipient,
// an amount or an asset the user did not write. A message that matches no template, or
// whose slots fail a check, goes to the planner as before.

// PlanTemplate is one reviewed program with typed slots.
type PlanTemplate struct {
	// Name is the template's identifier, such as "pay".
	Name string
	// Description tells the choosing model when the template applies.
	Description string
	Slots       []TemplateSlot
	// Program is the reviewed program. It reads each slot as a variable of the same name.
	Program string
}

// TemplateSlot is one value the choosing model copies from the message.
type TemplateSlot struct {
	Name string
	Desc string
	// Pattern is the regular expression a value must match in full, such as a handle or
	// an amount. Slots of the same name in different templates must share it.
	Pattern string
	// MaxLength bounds the value.
	MaxLength int
	// FoldCase lets the value match the message regardless of case, for asset symbols.
	FoldCase bool
}

const chooseTool = "choose"

const chooseSystem = `You sort a wallet request into one of a few fixed plans.
Answer only by calling the tool "choose".
Set template to the plan that does exactly what the message asks, or to "none" when no plan fits or you are unsure.
Copy each slot value exactly as it appears in the message. Never change, complete or invent a value. Leave out a slot the message does not give.`

// CodeTemplateConfig ends a planned turn whose templates are inconsistent.
const CodeTemplateConfig = "TEMPLATE_CONFIG"

// chooseSchema is the choosing model's answer schema: the template name from a closed list
// and every slot of every template as an optional, pattern-bound string.
func chooseSchema(ts []PlanTemplate) (json.RawMessage, error) {
	names := make([]any, 0, len(ts)+1)
	props := map[string]any{}
	patterns := map[string]string{}
	for _, t := range ts {
		names = append(names, t.Name)
		for _, s := range t.Slots {
			if s.Name == "template" {
				return nil, fmt.Errorf("slot name %q is reserved", s.Name)
			}
			if prev, ok := patterns[s.Name]; ok && prev != s.Pattern {
				return nil, fmt.Errorf("slot %q has two patterns", s.Name)
			}
			if _, err := regexp.Compile(s.Pattern); err != nil {
				return nil, fmt.Errorf("slot %q: %w", s.Name, err)
			}
			patterns[s.Name] = s.Pattern
			max := s.MaxLength
			if max <= 0 {
				max = 64
			}
			props[s.Name] = map[string]any{"type": "string", "pattern": s.Pattern, "maxLength": max}
		}
	}
	names = append(names, "none")
	props["template"] = map[string]any{"type": "string", "enum": names}
	b, err := json.Marshal(map[string]any{
		"type": "object", "properties": props, "required": []string{"template"}, "additionalProperties": false,
	})
	if err != nil {
		return nil, err
	}
	if err := model.CheckSchema(b); err != nil {
		return nil, err
	}
	return b, nil
}

func chooseDescription(ts []PlanTemplate) string {
	var b strings.Builder
	b.WriteString("Choose a plan and copy its slots from the message. Plans:\n")
	for _, t := range ts {
		b.WriteString("- " + t.Name + ": " + t.Description)
		if len(t.Slots) > 0 {
			var slots []string
			for _, s := range t.Slots {
				slots = append(slots, s.Name+" ("+s.Desc+")")
			}
			b.WriteString(" Slots: " + strings.Join(slots, ", ") + ".")
		}
		b.WriteString("\n")
	}
	b.WriteString("- none: no plan fits.")
	return b.String()
}

// chooseTemplate asks the choosing model for a template and checks its slots. It returns
// nil when no template applies, so the turn falls back to the planner. The choosing model
// reads only the user's own message, through the reader model when one is set, which a
// planned turn requires to be on this computer.
func (pr *plannedRun) chooseTemplate() (*PlanTemplate, map[string]string, error) {
	ts := pr.p.Templates
	if len(ts) == 0 {
		return nil, nil, nil
	}
	schema, err := chooseSchema(ts)
	if err != nil {
		return nil, nil, err
	}
	out, err := pr.modelStep(pr.r.ctx, model.Request{
		ModelID: pr.readerModelID(), System: chooseSystem,
		History: []model.Message{{Role: model.RoleUser, Text: pr.r.t.UserText}},
		Catalog: []model.Tool{{Name: chooseTool, Description: chooseDescription(ts), Params: schema}},
	}, false)
	if err != nil {
		// A stopped or ended turn is reported by pr.end; any other model failure only
		// means no template was chosen.
		if pr.end != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}
	for _, call := range out.Calls {
		if call.Name != chooseTool || model.ValidateArgs(schema, call.Args) != nil {
			continue
		}
		return pickTemplate(ts, call.Args, pr.r.t.UserText)
	}
	return nil, nil, nil
}

// pickTemplate checks a choice: the template exists, it has every slot, every slot
// matches its pattern in full, and every value appears in the message as a whole word.
// Any failure returns no template.
func pickTemplate(ts []PlanTemplate, args json.RawMessage, message string) (*PlanTemplate, map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(args))
	var choice map[string]string
	if err := dec.Decode(&choice); err != nil {
		return nil, nil, nil
	}
	for i := range ts {
		t := &ts[i]
		if t.Name != choice["template"] {
			continue
		}
		vars := map[string]string{}
		for _, s := range t.Slots {
			v, ok := choice[s.Name]
			if !ok || v == "" {
				return nil, nil, nil
			}
			re, err := regexp.Compile("^(?:" + s.Pattern + ")$")
			if err != nil || !re.MatchString(v) {
				return nil, nil, nil
			}
			if !inMessage(message, v, s.FoldCase) {
				return nil, nil, nil
			}
			vars[s.Name] = v
		}
		// A slot of another template must not be set: the choice must be exactly this plan.
		for k := range choice {
			if k == "template" {
				continue
			}
			if _, ok := vars[k]; !ok {
				return nil, nil, nil
			}
		}
		return t, vars, nil
	}
	return nil, nil, nil
}

// inMessage reports whether v appears in message as a whole word: not inside a longer run
// of letters, digits or underscores, and not next to a dot that continues a number, so
// "0.1" is not found inside "10.15" while "ETH." at the end of a sentence is found.
func inMessage(message, v string, fold bool) bool {
	hay, needle := message, v
	if fold {
		hay, needle = strings.ToLower(hay), strings.ToLower(needle)
	}
	for from := 0; from <= len(hay)-len(needle); {
		i := strings.Index(hay[from:], needle)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(needle)
		before := i > 0 && (slotWordByte(hay[i-1]) || hay[i-1] == '.' && i > 1 && isDigitByte(hay[i-2]))
		after := end < len(hay) && (slotWordByte(hay[end]) || hay[end] == '.' && end+1 < len(hay) && isDigitByte(hay[end+1]))
		if !before && !after {
			return true
		}
		from = i + 1
	}
	return false
}

func slotWordByte(b byte) bool {
	return isDigitByte(b) || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_'
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

// runTemplate runs a chosen template through the same interpreter, tools and policies as
// a planned program.
func (pr *plannedRun) runTemplate(agent *capflow.Agent, t *PlanTemplate, vars map[string]string) (capflow.Result, error) {
	pr.r.notifyStep(NoticeModel, "Using the plan "+t.Name)
	return agent.RunFixed(pr.r.ctx, pr.request(), t.Program, vars)
}

package openai

import "testing"

func TestStripLeakedToolXML(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "screenshot2_exact_orphan_function_and_tool_call_closer",
			in:   "<function=web_documents> <parameter=find> ETH price USD </parameter> </function> </tool_call>\n\nI see the issue - I need to use the correct tool names.",
			want: "I see the issue - I need to use the correct tool names.",
		},
		{
			name: "full_tool_call_block",
			in:   "<tool_call>\n<function=chain_get_balance></function>\n</tool_call>\nHere is your balance.",
			want: "Here is your balance.",
		},
		{
			name: "inline_tool_call_preserves_surrounding_prose",
			in:   "Checking now.<tool_call>{\"name\":\"defi_read\"}</tool_call> Done.",
			want: "Checking now. Done.",
		},
		{
			name: "invoke_and_function_calls_stripped",
			in:   "<function_calls><invoke name=\"web_search\"><parameter name=\"q\">eth</parameter></invoke></function_calls>\nAnswer.",
			want: "Answer.",
		},
		{
			name: "stray_closing_tags_stripped",
			in:   "</parameter></function></tool_call>\nClean reply.",
			want: "Clean reply.",
		},
		{
			name: "unclosed_leaked_block_stripped_at_eof",
			in:   "Hello.<tool_call><function=broken",
			want: "Hello.",
		},
		{
			name: "normal_math_comparisons_and_html_preserved",
			in:   "If 10000 ETH < 50 USD and a <= b, see <code>help</code>.",
			want: "If 10000 ETH < 50 USD and a <= b, see <code>help</code>.",
		},
		{
			name: "unicode_case_expanding_rune_inside_and_around_tags",
			in:   "Prefix \u023a <TOOL_CALL>payload \u023a\u023a</TOOL_CALL> suffix \u023a.",
			want: "Prefix \u023a  suffix \u023a.",
		},
		{
			name: "unicode_case_shrinking_runes_inside_and_around_tags",
			in:   "<Function=web_fetch>\u0130\u212a\u2126</Function>\n\u0130stanbul 5\u212a 10\u2126",
			want: "\u0130stanbul 5\u212a 10\u2126",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/nonstream", func(t *testing.T) {
			if got := stripLeakedToolXML(tc.in); got != tc.want {
				t.Fatalf("stripLeakedToolXML = %q, want %q", got, tc.want)
			}
		})
		t.Run(tc.name+"/stream_1byte", func(t *testing.T) {
			var f toolXMLFilter
			var got string
			for i := 0; i < len(tc.in); i++ {
				got += f.Write(tc.in[i : i+1])
			}
			got += f.Flush()
			if got != tc.want {
				t.Fatalf("1-byte streamed filter = %q, want %q", got, tc.want)
			}
		})
		t.Run(tc.name+"/stream_5byte", func(t *testing.T) {
			var f toolXMLFilter
			var got string
			for i := 0; i < len(tc.in); i += 5 {
				end := min(i+5, len(tc.in))
				got += f.Write(tc.in[i:end])
			}
			got += f.Flush()
			if got != tc.want {
				t.Fatalf("5-byte streamed filter = %q, want %q", got, tc.want)
			}
		})
	}
}

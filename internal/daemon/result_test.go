// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"fmt"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/platform/server"
)

// TestAResultThatIsTooLarge: a tool's result that no message on the link can hold arrives cut, and says how large it was.
// What comes after it arrives on the same connection.
func TestAResultThatIsTooLarge(t *testing.T) {
	const most = server.MaxMessage
	large := strings.Repeat("é", most/2)
	fits := large[:most-1<<20]
	inAll := func(n int) string { return fmt.Sprintf("… (%d bytes in all)", n) }
	for _, tc := range []struct {
		name, output, report string // as the harness reports them, in JSON
		starts, ends         string // the output that arrives
		wantReport           string
	}{
		{"fits", `"` + fits + `"`, `{"lines":3}`, fits, "é", `{"lines":3}`},
		{"the report is too large", `"edited"`, `{"originalFile":"` + large + `"}`, "edited", "edited", `"` + inAll(most+len(`{"originalFile":""}`)) + `"`},
		{"the output is too large", `"` + large + `"`, "", fits, inAll(most), ""},
		{"both are", `[{"data":"` + large + `"}]`, `{"base64":"` + large + `"}`, `[{"data":"`, inAll(most + len(`[{"data":""}]`)), `"` + inAll(most+len(`{"base64":""}`)) + `"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			a, _ := e.running("ses_1")
			content := `{"tool":"edit_file","isError":false,"output":` + tc.output
			if tc.report != "" {
				content += `,"report":` + tc.report
			}
			a.Emit(finished("main", message(types.KindAssistantToolResult, "", content+"}")),
				turnEnded(types.OutcomeCompleted))
			e.gw.WaitLog("ses_1", "session.turn.ended main completed")
			r := findEvent(e, "message.created", "main").GetData().GetMessageCreated().GetMessage().GetToolResult()
			out := r.GetOutput().GetStringValue()
			if !strings.HasPrefix(out, tc.starts) || !strings.HasSuffix(out, tc.ends) {
				t.Errorf("the output has %d bytes and ends with %q", len(out), out[max(0, len(out)-60):])
			}
			report := ""
			if r.GetReport() != nil {
				b, err := r.GetReport().MarshalJSON()
				if err != nil {
					t.Fatal(err)
				}
				report = string(b)
			}
			if report != tc.wantReport {
				t.Errorf("the report is %.200s, want %s", report, tc.wantReport)
			}
			if n := len(e.gw.Hellos()); n != 1 {
				t.Errorf("the daemon connected %d times", n)
			}
		})
	}
}

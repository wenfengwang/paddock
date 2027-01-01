// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"net/http"
	"testing"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

func TestAnAnswerThatIsNoJSONHasNoReport(t *testing.T) {
	x := newEnv(t)
	x.openai.replyWith(http.StatusOK, "application/json", nil, []byte(`{"usage":{"input_tokens":5,"output_tokens":7},"output":[`))
	x.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"`+targetModel[vendors.OpenAI]+`"}`))
	if calls := x.waitCalls(1); len(calls) != 1 || calls[0].Usage != (usage.Tokens{}) || calls[0].ReportKind != usage.ReportMissing {
		t.Errorf("recorded %+v, want one call without a report", calls)
	}
}

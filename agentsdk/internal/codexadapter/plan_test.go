// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"maps"
	"testing"

	"go.paddockai.dev/agentsdk/types"
)

func TestPlanStatusMapsOntoEnum(t *testing.T) {
	newScript().started().
		notify("turn/plan/updated", `{'threadId':'thr-main','turnId':'t1','explanation':null,'plan':[{'step':'inProgress','status':'inProgress'},{'step':'completed','status':'completed'},{'step':'pending','status':'pending'},{'step':'blocked','status':'blocked'}]}`).
		turnCompleted(mainThread, "t1", "completed").use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	got := map[string]types.PlanStatus{}
	for _, item := range a.Next("plan", on[created](types.MainThreadID)).Data.(created).Message.GetPlan().GetItems() {
		got[item.Text] = types.PlanStatus(item.Status)
	}
	if want := map[string]types.PlanStatus{"inProgress": types.PlanInProgress, "completed": types.PlanCompleted, "pending": types.PlanPending, "blocked": types.PlanPending}; !maps.Equal(got, want) {
		t.Errorf("the plan's items are %v, want %v", got, want)
	}
}

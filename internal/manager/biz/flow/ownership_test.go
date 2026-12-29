package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ongridio/ongrid/internal/manager/biz/artifact"
	model "github.com/ongridio/ongrid/internal/manager/model/flow"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

type actorRecorder chan uint64

func (a actorRecorder) InvokeTool(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	id, _ := artifact.Caller(ctx)
	a <- id
	return json.RawMessage("{}"), nil
}

func TestFlowActorSurvivesDetachedExecution(t *testing.T) {
	owner, caller := uint64(21), uint64(42)
	for _, trigger := range []string{NodeTriggerManual, NodeTriggerCron} {
		graph := fmt.Sprintf(`{"nodes":[{"id":"start","type":"%s","config":{"cron":"0 9 * * *"}},{"id":"page","type":"tool","config":{"tool":"serve_page","args":{}}}],"edges":[{"id":"e","source":"start","target":"page"}]}`, trigger)
		repo := &triggerReproRepo{flow: &model.Flow{ID: 1, GraphJSON: graph, CreatedBy: &owner, Enabled: true, Version: 1}}
		runs := &triggerReproRuns{fakeRunRepo: &fakeRunRepo{}, done: make(chan *model.FlowRun, 1)}
		actors := make(actorRecorder, 1)
		uc := NewUsecase(repo, runs, NewEngine(Executors{Tools: actors}, runs, nil), nil)
		ctx := artifact.WithActor(t.Context(), caller)
		_, err := uc.Update(ctx, 1, CreateInput{GraphJSON: graph})
		require.ErrorIs(t, err, errs.ErrForbidden)
		var run *model.FlowRun
		want := owner
		if trigger == NodeTriggerManual {
			want = caller
			run, err = uc.Trigger(ctx, 1, nil, &caller)
		} else {
			run, err = uc.TriggerEvent(t.Context(), 1, trigger, "start", nil)
		}
		require.NoError(t, err)
		waitTriggerRun(t, runs)
		require.Equal(t, want, *run.CreatedBy)
		require.Len(t, actors, 1)
		require.Equal(t, want, <-actors)
	}
}

package startdefaults_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/startdefaults"
	"github.com/nwverse/persona/server/internal/prompts"
)

func TestTaskTypesMatchTaskPlanSchema(t *testing.T) {
	var schema struct {
		Properties struct {
			Tasks struct {
				Items struct {
					Properties struct {
						TaskType struct {
							Enum []string `json:"enum"`
						} `json:"task_type"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"tasks"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(prompts.Tool("task_plan").InputSchema), &schema); err != nil {
		t.Fatal(err)
	}
	planned := schema.Properties.Tasks.Items.Properties.TaskType.Enum
	if len(planned) == 0 || !slices.Equal(planned, startdefaults.TaskTypes()) {
		t.Fatalf("task_plan enum = %v, start-defaults enum = %v", planned, startdefaults.TaskTypes())
	}
}

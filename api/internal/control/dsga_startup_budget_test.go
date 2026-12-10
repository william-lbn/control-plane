package control

import (
	"testing"
	"time"
)

func TestComputeStartupBudget(t *testing.T) {
	for _, input := range []string{"0", "-1", "1.5", "3m", "2147483648", "invalid"} {
		if _, err := parseComputeStartupBudget(input); err == nil {
			t.Fatalf("accepted invalid budget %q", input)
		}
	}
	for _, tc := range []struct {
		input              string
		startup, operation time.Duration
	}{
		{"", 5 * time.Minute, 10 * time.Minute},
		{"30", 30 * time.Second, 8 * time.Minute},
		{"720", 12 * time.Minute, 17 * time.Minute},
	} {
		startup, err := parseComputeStartupBudget(tc.input)
		if err != nil || startup != tc.startup {
			t.Fatalf("budget %q: %v %v", tc.input, startup, err)
		}
		s := &server{computeStartupBudget: startup}
		if s.startupBudget() != startup {
			t.Fatal("original VM wait lost its configured deadline")
		}
		for _, action := range []string{"create_project_dsga_v1", "create_endpoint_dsga_v1", dsgaResumeAction} {
			if got := s.operationBudget(action); got != tc.operation {
				t.Errorf("%s got %s want %s", action, got, tc.operation)
			}
		}
		for _, action := range []string{"create_branch_dsga_v1", dsgaSuspendAction, "delete_project", "deploy_function"} {
			if got := s.operationBudget(action); got != ordinaryOperationBudget {
				t.Errorf("unrelated %s got %s", action, got)
			}
		}
	}
}

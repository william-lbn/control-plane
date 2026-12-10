package control

import (
	"errors"
	"strconv"
	"time"
)

const (
	computeStartupBudgetEnv     = "NEON_DSGA_COMPUTE_STARTUP_TIMEOUT_SECONDS"
	defaultComputeStartupBudget = 5 * time.Minute
	ordinaryOperationBudget     = 8 * time.Minute
	// Existing create/resume budget includes five minutes for storage, native
	// initialization, qualification, route publication and SQL outside VM startup.
	computeOtherStepsBudget = 5 * time.Minute
)

func parseComputeStartupBudget(value string) (time.Duration, error) {
	if value == "" {
		return defaultComputeStartupBudget, nil
	}
	seconds, err := strconv.ParseUint(value, 10, 31)
	if err != nil || seconds == 0 {
		return 0, errors.New(computeStartupBudgetEnv + " must be a positive 32-bit integer number of seconds")
	}
	return time.Duration(seconds) * time.Second, nil
}

func (s *server) startupBudget() time.Duration {
	if s.computeStartupBudget == 0 {
		return defaultComputeStartupBudget
	}
	return s.computeStartupBudget
}

func (s *server) operationBudget(action string) time.Duration {
	switch action {
	case "create_project_dsga_v1", "create_endpoint_dsga_v1", dsgaResumeAction:
		return max(ordinaryOperationBudget, s.startupBudget()+computeOtherStepsBudget)
	default:
		return ordinaryOperationBudget
	}
}

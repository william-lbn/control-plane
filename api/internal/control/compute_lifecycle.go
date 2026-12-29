package control

import (
	"errors"
	"os"
)

// Keep the API projection and the exact integer validator aligned with
// 001_core and 006_endpoint_lifecycle. No client-side fallback or rounding.
const (
	minimumIdleSeconds = 60
	maximumIdleSeconds = 3600
	defaultIdleSeconds = 300
	idleStepSeconds    = 1
)

var errLifecycleUnavailable = errors.New("automatic suspension unavailable for selected compute")
var errLifecycleInvalid = errors.New("invalid compute lifecycle")

type computeLifecycle struct {
	ScaleToZero        bool `json:"scale_to_zero"`
	IdleTimeoutSeconds int  `json:"idle_timeout_seconds"`
}

func defaultComputeLifecycle() computeLifecycle {
	return computeLifecycle{IdleTimeoutSeconds: defaultIdleSeconds}
}

func (p computeLifecycle) valid() bool {
	return p.IdleTimeoutSeconds >= minimumIdleSeconds && p.IdleTimeoutSeconds <= maximumIdleSeconds &&
		(p.IdleTimeoutSeconds-minimumIdleSeconds)%idleStepSeconds == 0
}

// The zero value is reserved for an omitted group. Reject null, an omitted
// boolean, fractions and out-of-range seconds even when disabling the policy.
func (p *computeLifecycle) UnmarshalJSON(raw []byte) error {
	var body struct {
		ScaleToZero        *bool `json:"scale_to_zero"`
		IdleTimeoutSeconds int   `json:"idle_timeout_seconds"`
	}
	if decodeDSGAObject(raw, &body) != nil || body.ScaleToZero == nil {
		return errLifecycleInvalid
	}
	value := computeLifecycle{*body.ScaleToZero, body.IdleTimeoutSeconds}
	if !value.valid() {
		return errLifecycleInvalid
	}
	*p = value
	return nil
}

type lifecycleCapability struct {
	ResumeMode                string `json:"resume_mode"`
	Enabled                   bool   `json:"enabled"`
	CanDisable                bool   `json:"can_disable"`
	Reason                    string `json:"reason"`
	MinIdleTimeoutSeconds     int    `json:"min_idle_timeout_seconds"`
	MaxIdleTimeoutSeconds     int    `json:"max_idle_timeout_seconds"`
	StepSeconds               int    `json:"step_seconds"`
	DefaultIdleTimeoutSeconds int    `json:"default_idle_timeout_seconds"`
	DefaultScaleToZero        bool   `json:"default_scale_to_zero"`
}

func idleCapability(reason string, canDisable bool) lifecycleCapability {
	def := defaultComputeLifecycle()
	return lifecycleCapability{
		Enabled: reason == "available", CanDisable: canDisable, Reason: reason, ResumeMode: "unverified",
		MinIdleTimeoutSeconds: minimumIdleSeconds, MaxIdleTimeoutSeconds: maximumIdleSeconds,
		DefaultIdleTimeoutSeconds: def.IdleTimeoutSeconds, DefaultScaleToZero: def.ScaleToZero,
		StepSeconds: idleStepSeconds,
	}
}

func legacyIdleCapability() lifecycleCapability {
	if os.Getenv("NEON_V2_SCALE_ZERO_ENABLED") != "true" {
		return idleCapability("legacy_auto_suspend_disabled", true)
	}
	return idleCapability("available", true)
}

// Availability concerns policy configuration only. The controller must
// independently prove current ownership, idleness and live SQL eligibility.
func (s *server) dsgaIdleCapability(supply bool, birth bool) lifecycleCapability {
	switch {
	case s.kube == nil || !creationEnabled() || len(s.idempotencyKey) < 32 || (birth && os.Getenv("NEON_DSGA_CREATE_ENABLED") != "true"):
		return idleCapability("creation_disabled", true)
	case os.Getenv("NEON_DSGA_SUSPENSION_ENABLED") != "true":
		return idleCapability("dsga_resume_disabled", true)
	case !dsgaAutoSuspensionEnabled():
		return idleCapability("dsga_auto_suspend_disabled", true)
	case !supply:
		return idleCapability("dsga_supply_required", true)
	default:
		return idleCapability("available", true)
	}
}

func (s *server) birthIdleCapability(policy dsgaCreationPolicy) lifecycleCapability {
	if !policy.RetainedCatalog {
		return idleCapability("runtime_unavailable", true)
	}
	return s.dsgaIdleCapability(policy.VM.supply() != nil, true)
}

func (s *server) defaultsView(d projectComputeDefaults, c projectComputeCatalog) (projectComputeDefaults, error) {
	view, err := d.view(c)
	if err != nil {
		return view, err
	}
	if view.Stale {
		view.LifecycleCapability = idleCapability("runtime_unavailable", true)
		return view, nil
	}
	_, _, creation, err := d.selectCompute(c, view.FlavorID, &view.Autoscaling)
	if err != nil {
		return view, err
	}
	view.LifecycleCapability = s.birthIdleCapability(creation)
	return view, nil
}

// A draft that predates lifecycle support always had scale_to_zero=false,
// with the historical endpoint column default. Never resolve project settings
// or change a timeout during replay.
func (s *server) frozenLifecycle(d dsgaCreationDraft) (computeLifecycle, error) {
	if d.Lifecycle == nil {
		return defaultComputeLifecycle(), nil
	}
	if !d.Lifecycle.valid() {
		return computeLifecycle{}, errDSGACreationPlan
	}
	if d.Lifecycle.ScaleToZero && !s.dsgaIdleCapability(d.Plan.VM.supply() != nil, true).Enabled {
		return computeLifecycle{}, errLifecycleUnavailable
	}
	return *d.Lifecycle, nil
}

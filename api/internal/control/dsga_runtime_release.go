package control

import (
	"errors"
	"os"
	"slices"
)

var errDSGARuntimeUnavailable = errors.New("requested PostgreSQL runtime is not configured")

// 这里只列已实现共同原生合同的适配版本；不是对现场镜像或E2E的认证。
// 具体版本是否可创建由可信发行目录、创建开关及Worker能力共同决定。
func dsgaSupportedPostgresVersion(version uint32) bool {
	return version == 17 || version == 18
}

func (policy dsgaCreationPolicy) postgresVersion() uint32 {
	if policy.PostgresVersion == 0 {
		return 17
	}
	return policy.PostgresVersion
}

// 发行目录只供平台进程配置。API请求仅选择版本/地域/已配置规格，不能传镜像、预算、
// 节点名单或原生协议。完整选中项随后冻结到原Operation，恢复不重读目录。
// 单版本旧变量保持兼容；同时设置两种来源必须报错，不能悄悄覆盖。
type dsgaRuntimeCatalog struct {
	ProtocolVersion uint32              `json:"protocol_version"`
	Releases        []dsgaProjectPolicy `json:"releases"`
}

func readDSGARuntimePolicies(namespace string) ([]dsgaProjectPolicy, error) {
	raw := os.Getenv("NEON_DSGA_RUNTIME_CATALOG")
	if raw == "" {
		policy, err := readDSGAProjectPolicy(namespace)
		if err != nil {
			return nil, err
		}
		if err := policy.Creation.VM.validateCompactCatalogAdmission(); err != nil {
			return nil, err
		}
		return []dsgaProjectPolicy{policy}, nil
	}
	var catalog dsgaRuntimeCatalog
	if os.Getenv("NEON_DSGA_CREATION_POLICY") != "" || decodeDSGAObject([]byte(raw), &catalog) != nil || (catalog.ProtocolVersion < 1 || catalog.ProtocolVersion > 3) || len(catalog.Releases) == 0 || len(catalog.Releases) > 32 {
		return nil, errDSGACreationPlan
	}
	type key struct {
		version uint32
		region  string
	}
	seen := map[key]map[string]bool{}
	defaults := map[key]bool{}
	storage := map[key]dsgaStorageProfile{}
	for _, policy := range catalog.Releases {
		// v2目录必须自动供应；历史v1仅保留原发行读取，不能默默补运行配置。
		if catalog.ProtocolVersion >= 2 && policy.Creation.VM.supply() == nil {
			return nil, errDSGACreationPlan
		}
		// 新目录显式选择PG版本及硬预算合同v3；历史v2不被迁移或自动改写。
		if policy.Creation.PostgresVersion == 0 || policy.Creation.NativeBootstrapVersion.selected() != 3 {
			return nil, errDSGACreationPlan
		}
		if err := policy.Creation.VM.validateCompactCatalogAdmission(); err != nil {
			return nil, err
		}
		if _, err := validateDSGAProjectPolicy(namespace, policy); err != nil {
			return nil, err
		}
		identity := key{policy.Creation.PostgresVersion, policy.Region}
		flavor := policy.Creation.FlavorID
		if policy.Creation.VM.cacheAllocationProfile() != nil && (catalog.ProtocolVersion < 3 || policy.DefaultFlavor) {
			return nil, errDSGACreationPlan
		}
		if catalog.ProtocolVersion < 3 && (policy.DefaultFlavor || flavor != "") ||
			catalog.ProtocolVersion == 3 && flavor == "" {
			return nil, errDSGACreationPlan
		}
		if seen[identity] == nil {
			seen[identity] = map[string]bool{}
			storage[identity] = policy.Creation.Storage
		} else if storage[identity] != policy.Creation.Storage {
			return nil, errDSGACreationPlan
		}
		if seen[identity][flavor] || defaults[identity] && policy.DefaultFlavor {
			return nil, errDSGACreationPlan
		}
		seen[identity][flavor] = true
		defaults[identity] = defaults[identity] || policy.DefaultFlavor || flavor == ""
	}
	for key := range seen {
		if !defaults[key] {
			return nil, errDSGACreationPlan
		}
	}
	return catalog.Releases, nil
}

func selectDSGAProjectPolicy(namespace string, version uint32, region string) (dsgaProjectPolicy, error) {
	return selectDSGAFlavorPolicy(namespace, version, region, "")
}

func selectDSGAFlavorPolicy(namespace string, version uint32, region, flavor string) (dsgaProjectPolicy, error) {
	policies, err := readDSGARuntimePolicies(namespace)
	if err != nil {
		return dsgaProjectPolicy{}, err
	}
	return selectDSGAFlavorFrom(policies, version, region, flavor)
}

func selectDSGAFlavorFrom(policies []dsgaProjectPolicy, version uint32, region, flavor string) (dsgaProjectPolicy, error) {
	var selected dsgaProjectPolicy
	count := 0
	for _, policy := range policies {
		eligible := flavor == "" && (policy.DefaultFlavor || policy.Creation.FlavorID == "") ||
			flavor != "" && policy.Creation.FlavorID == flavor
		if eligible && policy.Creation.postgresVersion() == version && (region == "" || policy.Region == region) {
			selected, count = policy, count+1
		}
	}
	// 未指定地域且同版本有多地域时不任意选第一项；调用者应显式选地域。
	if count != 1 {
		return dsgaProjectPolicy{}, errDSGARuntimeUnavailable
	}
	return selected, nil
}

// 公开投影仅包含产品选择项，绝不返回镜像、Service UID、节点或私有凭据来源。
// create_enabled表示平台开关，不表示创建完成；实际就绪仍由Operation及SQL回读决定。
type postgresRuntimeOption struct {
	VMSizeOptions       []createBounds      `json:"vm_size_options,omitempty"`
	LifecycleCapability lifecycleCapability `json:"lifecycle_capability"`
	CatalogVersion      string              `json:"catalog_version,omitempty"`
	ProjectCatalogGuard bool                `json:"project_catalog_guard,omitempty"`
	FixedCPUOnly        bool                `json:"fixed_cpu_only,omitempty"`
	DefaultBounds       *createBounds       `json:"default_bounds,omitempty"`
	PostgresVersion     uint32              `json:"postgres_version"`
	RegionID            string              `json:"region_id"`
	FlavorID            string              `json:"flavor_id,omitempty"`
	DefaultFlavor       bool                `json:"default_flavor,omitempty"`
	CreateEnabled       bool                `json:"create_enabled"`
	MemoryScaling       string              `json:"memory_scaling"`
	Bounds              createBounds        `json:"bounds"`
	CPUStepMilli        int                 `json:"cpu_step_milli,omitempty"`
	MemorySlotMiB       uint64              `json:"memory_slot_mib"`
	MemoryBirthRanges   *[]birthMemoryRange `json:"memory_birth_ranges,omitempty"`
	MinSelectableMaxCPU int                 `json:"min_selectable_max_cpu_milli,omitempty"`
}

// An explicitly disabled or empty DSGA setting still identifies a managed site.
// A missing catalog must never make a different provisioner available.
func managedProjectCreation() bool {
	for _, name := range []string{"NEON_DSGA_RUNTIME_CATALOG", "NEON_DSGA_CREATION_POLICY", "NEON_DSGA_CREATE_ENABLED"} {
		if _, configured := os.LookupEnv(name); configured {
			return true
		}
	}
	return false
}

// The two public projections and the sizing summary share one validated catalog snapshot.
func (s *server) runtimeChoices() (runtimes, flavors []postgresRuntimeOption) {
	runtimes, flavors = []postgresRuntimeOption{}, []postgresRuntimeOption{}
	if !managedProjectCreation() {
		return []postgresRuntimeOption{{PostgresVersion: 16, LifecycleCapability: legacyIdleCapability(), RegionID: "rke2-lab", CreateEnabled: creationEnabled(), MemoryScaling: "vm", Bounds: defaults(nil), MemorySlotMiB: vmSlotMiB, VMSizeOptions: vmSizeOptions()}}, flavors
	}
	if s.kube == nil {
		return
	}
	policies, err := readDSGARuntimePolicies(s.kube.namespace)
	if err != nil {
		return
	}
	enabled := creationEnabled() && os.Getenv("NEON_DSGA_CREATE_ENABLED") == "true" && len(s.idempotencyKey) >= 32
	birthRanges := s.birthRanges.forPolicies(policies)
	type scope struct {
		major  uint32
		region string
	}
	versions := make(map[scope]string)
	for i, p := range policies {
		option := postgresRuntimeOption{PostgresVersion: p.Creation.postgresVersion(), RegionID: p.Region, CreateEnabled: enabled,
			MemoryScaling: "vm_and_postgres", Bounds: p.Bounds, CPUStepMilli: dsgaCPUStepMilli, MemorySlotMiB: p.Creation.MemorySlotBytes / (1 << 20),
			MemoryBirthRanges: birthRanges[i]}
		key := scope{option.PostgresVersion, option.RegionID}
		if versions[key] == "" {
			defaults := projectComputeDefaults{PostgresVersion: key.major, RegionID: key.region}
			versions[key] = defaults.catalog(policies).version
		}
		option.CatalogVersion = versions[key]
		option.ProjectCatalogGuard = true
		option.LifecycleCapability = s.birthIdleCapability(p.Creation)
		if p.ComputeSizing != nil {
			initial := p.initialBounds()
			option.DefaultBounds = &initial
			option.FixedCPUOnly = p.singleCPUAtBirth()
		}
		if p.Creation.VM.fixedMemoryProfile() {
			option.MemoryScaling = "fixed"
		}
		if option.MemoryBirthRanges != nil && len(*option.MemoryBirthRanges) == 0 {
			option.CreateEnabled = false
			option.LifecycleCapability = idleCapability("runtime_unavailable", true)
		}
		if option.MemoryBirthRanges != nil {
			option.MinSelectableMaxCPU = p.minSelectableMaxCPU()
		}
		if p.Creation.FlavorID == "" || p.DefaultFlavor {
			runtimes = append(runtimes, option)
		}
		if p.Creation.FlavorID != "" {
			option.FlavorID, option.DefaultFlavor = p.Creation.FlavorID, p.DefaultFlavor
			flavors = append(flavors, option)
		}
	}
	return
}

type runtimeSizingLimits struct {
	*createBounds
	MemorySlots []uint64 `json:"supported_memory_slot_mib"`
}

func sizingLimits(runtimes, flavors []postgresRuntimeOption) runtimeSizingLimits {
	choices := flavors
	if len(choices) == 0 {
		choices = runtimes
	}
	limits := runtimeSizingLimits{MemorySlots: []uint64{}}
	if len(choices) == 0 {
		return limits
	}
	bounds := choices[0].Bounds
	for _, option := range choices {
		bounds.MinCPU = min(bounds.MinCPU, option.Bounds.MinCPU)
		bounds.MaxCPU = max(bounds.MaxCPU, option.Bounds.MaxCPU)
		bounds.MinMem = min(bounds.MinMem, option.Bounds.MinMem)
		bounds.MaxMem = max(bounds.MaxMem, option.Bounds.MaxMem)
		// Some VM selections are smaller than the initial offer.
		for _, b := range option.VMSizeOptions {
			bounds.MinCPU = min(bounds.MinCPU, b.MinCPU)
			bounds.MaxCPU = max(bounds.MaxCPU, b.MaxCPU)
			bounds.MinMem = min(bounds.MinMem, b.MinMem)
			bounds.MaxMem = max(bounds.MaxMem, b.MaxMem)
		}
		limits.MemorySlots = append(limits.MemorySlots, option.MemorySlotMiB)
	}
	slices.Sort(limits.MemorySlots)
	limits.MemorySlots = slices.Compact(limits.MemorySlots)
	limits.createBounds = &bounds
	return limits
}

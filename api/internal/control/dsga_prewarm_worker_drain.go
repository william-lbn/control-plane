package control

import dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"

type dsgaPrewarmDrain struct {
	OperationDigest string
	RequestSHA256   string
	Compute         dsgapi.PrewarmReceipt
	Shards          []dsgaPrewarmProviderReceipt
}

// drain requires separately confirmed Compute exit and I/O closure from each
// original provider. A caller can submit this observation to the original
// budget authority, where the Host/Guest reuse and release rules still apply.
func (p dsgaPrewarmWorkerPlan) drain(
	checkpoint dsgapi.PrewarmCheckpoint, originalRequest string,
	compute dsgapi.PrewarmReceipt, providers []dsgaPrewarmWorkerSource,
) (dsgaPrewarmDrain, error) {
	var zero dsgaPrewarmDrain
	if p.validate() != nil || checkpoint.Validate() != nil || checkpoint.Intent != p.Intent ||
		checkpoint.Phase != "local_exited" || checkpoint.ProviderPlanSHA256 != p.Compute.OperationDigest ||
		checkpoint.ProviderRequestSHA256 != originalRequest || compute.Validate(p.Intent) != nil ||
		compute.State != "local_exited" || len(providers) != len(p.Shards) {
		return zero, errDSGAPrewarmProvider
	}
	exact, err := p.confirmProviderDrain(providers)
	if err != nil {
		return zero, err
	}
	computeRelease := *compute.ReleaseAuthorized
	compute.ReleaseAuthorized = &computeRelease
	return dsgaPrewarmDrain{OperationDigest: p.Compute.OperationDigest,
		RequestSHA256: originalRequest, Compute: compute, Shards: exact}, nil
}

func (p dsgaPrewarmWorkerPlan) confirmProviderDrain(providers []dsgaPrewarmWorkerSource) ([]dsgaPrewarmProviderReceipt, error) {
	if p.validate() != nil || len(providers) != len(p.Shards) {
		return nil, errDSGAPrewarmProvider
	}
	exact := make([]dsgaPrewarmProviderReceipt, len(providers))
	for index, source := range providers {
		shard := p.Shards[index]
		provider := source.Receipt
		if source.Provider == nil || source.ServiceUID != shard.ServiceUID || source.Provider.pageStreamHost != shard.Endpoint.Host ||
			source.Provider.pageStreamPort != shard.Endpoint.Port || provider.validate(shard.Grant) != nil ||
			provider.Phase != "completed" && provider.Phase != "cancelled" {
			return nil, errDSGAPrewarmProvider
		}
		hostRelease := *provider.HostReleaseAuthorized
		provider.HostReleaseAuthorized = &hostRelease
		exact[index] = provider
	}
	return exact, nil
}

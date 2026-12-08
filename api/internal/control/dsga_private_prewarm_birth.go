package control

import (
	"context"
	"encoding/json"
	"time"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

type dsgaPrivatePrewarmBirth struct {
	Trust              resourceguard.RuntimePrewarmTrust `json:"trust"`
	ValiditySeconds    uint32                            `json:"validity_seconds"`
	RenewBeforeSeconds uint32                            `json:"renew_before_seconds"`
}

func (p dsgaPrivatePrewarmBirth) valid() bool {
	return p.Trust.Validate() == nil && p.ValiditySeconds >= 3600 && p.ValiditySeconds <= 90*24*60*60 &&
		p.RenewBeforeSeconds >= 300 && p.RenewBeforeSeconds < p.ValiditySeconds
}

func (p dsgaPrivatePrewarmBirth) apply(vm *vmv1.VirtualMachine) error {
	server, err := p.Trust.ServerName(vm.Name)
	if err != nil || p.Trust.Namespace != vm.Namespace {
		return errDSGACreationPlan
	}
	vm.Spec.TLS = &vmv1.TLSProvisioning{
		CertificateIssuer: p.Trust.CertificateIssuer, ServerName: server, MountPath: resourceguard.FixedManagementTLSPath,
		ExpireAfter: metav1.Duration{Duration: time.Duration(p.ValiditySeconds) * time.Second},
		RenewBefore: metav1.Duration{Duration: time.Duration(p.RenewBeforeSeconds) * time.Second},
	}
	for _, port := range vm.Spec.Guest.Ports {
		if port.Port == int(p.Trust.Port) || port.Name == resourceguard.RuntimePrewarmPortName {
			return errDSGACreationPlan
		}
	}
	vm.Spec.Guest.Ports = append(vm.Spec.Guest.Ports, vmv1.Port{Name: resourceguard.RuntimePrewarmPortName, Port: int(p.Trust.Port), Protocol: vmv1.ProtocolTCP})
	return nil
}

func dsgaPrivatePrewarmOwner(vm *vmv1.VirtualMachine, refs []metav1.OwnerReference) bool {
	if len(refs) != 1 {
		return false
	}
	ref := refs[0]
	return vm.UID != "" && ref.UID == vm.UID && ref.Name == vm.Name && ref.Kind == "VirtualMachine" &&
		ref.APIVersion == vmv1.SchemeGroupVersion.String() && ref.Controller != nil && *ref.Controller
}

func (p dsgaPrivatePrewarmBirth) desiredService(vm *vmv1.VirtualMachine, intent createPayload, operation string) *core.Service {
	controller, block := true, false
	port := int32(p.Trust.Port)
	return &core.Service{
		ObjectMeta: metav1.ObjectMeta{Name: vm.Name + dsgaPrivatePrewarmServiceSuffix, Namespace: vm.Namespace,
			Labels: credentialLabels(intent.ProjectID, intent.EndpointID), Annotations: map[string]string{dsgaCredentialOperation: operation},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: vmv1.SchemeGroupVersion.String(), Kind: "VirtualMachine",
				Name: vm.Name, UID: vm.UID, Controller: &controller, BlockOwnerDeletion: &block}}},
		Spec: core.ServiceSpec{Type: core.ServiceTypeClusterIP, Selector: map[string]string{"vm.neon.tech/name": vm.Name},
			Ports: []core.ServicePort{{Name: "prewarm-https", Protocol: core.ProtocolTCP, Port: port, TargetPort: intstr.FromInt32(port)}}},
	}
}

func (p dsgaPrivatePrewarmBirth) confirmService(vm *vmv1.VirtualMachine, intent createPayload, operation string, service *core.Service, expected *dsgaPrivatePrewarmTarget) (dsgaPrivatePrewarmTarget, error) {
	if service == nil || !dsgaPrivatePrewarmOwner(vm, service.OwnerReferences) ||
		service.Annotations[dsgaCredentialOperation] != operation {
		return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
	}
	target := dsgaPrivatePrewarmTarget{ServiceUID: string(service.UID), Port: p.Trust.Port, ClusterDomain: p.Trust.ClusterDomain}
	if expected != nil && *expected != target {
		return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
	}
	if _, _, err := target.endpoint(service, vm.Namespace, vm.Name, intent.ProjectID, intent.EndpointID); err != nil {
		return dsgaPrivatePrewarmTarget{}, err
	}
	return target, nil
}

// Resolve the original Service before rendering the immutable Config Secret.
// If a Config already exists, its expected Service UID has priority over all
// names and annotations. A deleted or replaced Service cannot be recreated.
func (p dsgaPrivatePrewarmBirth) ensureService(ctx context.Context, clients coreclient.CoreV1Interface, vm *vmv1.VirtualMachine, intent createPayload, operation string) (dsgaPrivatePrewarmTarget, error) {
	var expected *dsgaPrivatePrewarmTarget
	bootstrap := vm.Spec.DSGABootstrap
	if bootstrap == nil {
		return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
	}
	config, err := clients.Secrets(vm.Namespace).Get(ctx, vm.Name+"-config", metav1.GetOptions{})
	if err == nil {
		var identity dsgaCredentialConfig
		if !dsgaOwnedSecret(config, vm.Namespace, vm.Name+"-config", intent.ProjectID, intent.EndpointID) ||
			!dsgaPrivatePrewarmOwner(vm, config.OwnerReferences) || config.Immutable == nil || !*config.Immutable ||
			config.Type != core.SecretTypeOpaque || bootstrap.ConfigSecretUID != "" && bootstrap.ConfigSecretUID != string(config.UID) ||
			json.Unmarshal(config.Data["config.json"], &identity) != nil || identity.Ctl.PrivatePrewarm == nil ||
			identity.Ctl.PrivatePrewarmTLS == nil || *identity.Ctl.PrivatePrewarmTLS != p.Trust {
			return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
		}
		expected = identity.Ctl.PrivatePrewarm
	} else if !apierrors.IsNotFound(err) || bootstrap.Ready || bootstrap.ConfigSecretUID != "" || !vm.DSGAUndispatched() {
		return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
	}

	desired := p.desiredService(vm, intent, operation)
	services := clients.Services(vm.Namespace)
	service, err := services.Get(ctx, desired.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && expected == nil {
		var created core.Service
		err = clients.RESTClient().Post().Namespace(vm.Namespace).Resource("services").Body(desired).MaxRetries(0).Do(ctx).Into(&created)
		if err != nil && !apierrors.IsAlreadyExists(err) || err == nil && created.UID == "" {
			return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
		}
		service, err = services.Get(ctx, desired.Name, metav1.GetOptions{})
		if err != nil || created.UID != "" && service.UID != created.UID {
			return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
		}
	}
	if err != nil {
		return dsgaPrivatePrewarmTarget{}, errDSGAPrivatePrewarmTransport
	}
	return p.confirmService(vm, intent, operation, service, expected)
}

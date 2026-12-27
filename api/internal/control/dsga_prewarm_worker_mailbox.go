package control

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"time"

	vmclient "github.com/neondatabase/autoscaling/neonvm/client/clientset/versioned/typed/neonvm/v1"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/util/patch"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var errDSGAPrewarmOwnerPending = errors.New("original prewarm Owner command remains unconfirmed")

// The current Operation lease must be confirmed before any dispatch. The
// expected prior mailbox value is taken from the operation's durable phase.
// It is never derived from an arbitrary replacement VM or a caller's body.
func publishDSGAPrewarmOwnerCommand(
	ctx context.Context, vms vmclient.VirtualMachineInterface, binding journal.Binding,
	authorizeOperation func(context.Context) error, prior string, original dsgapi.PrewarmOwnerCommand,
	key ed25519.PrivateKey, now time.Time,
) (string, error) {
	if vms == nil || authorizeOperation == nil || original.Incarnation != binding.Incarnation ||
		original.Command.Instance.VMUID != string(binding.VMUID) || len(prior) > 4096 {
		return "", errDSGAPrewarmOwnerPending
	}
	envelope, err := dsgapi.SignPrewarmOwnerCommand(original, key, now)
	if err != nil {
		return "", err
	}
	if prior != "" {
		var previous dsgapi.SignedPrewarmOwnerCommand
		if dsgapi.UnmarshalObject([]byte(prior), &previous) != nil {
			return "", errDSGAPrewarmOwnerPending
		}
		// A resolved prior step may have expired. Check its original signature
		// within its signed window without accepting a new or foreign choice.
		atIssue := time.Unix(int64(previous.Body.IssuedAt), 0)
		verified, _, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(prior), key.Public().(ed25519.PublicKey), atIssue)
		if err != nil || verified.Operation != original.Operation || verified.Incarnation != original.Incarnation ||
			*verified.Command.Key != *original.Command.Key {
			return "", errDSGAPrewarmOwnerPending
		}
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	current, err := vms.Get(ctx, binding.Name, metav1.GetOptions{})
	if err != nil {
		return "", errDSGAPrewarmOwnerPending
	}
	snapshot, err := journal.Inspect(current, binding)
	if err != nil || !snapshot.Dispatchable() {
		return "", errDSGAPrewarmOwnerPending
	}
	state := snapshot.State()
	if state.PGInstance == nil || dsgapi.CoordinationBinding(*state.PGInstance) != original.Command.Instance ||
		state.Owner.Epoch != original.Command.ExpectedOwnerEpoch || current.Spec.DSGABootstrap.ComputeInstanceID != original.Command.Instance.ComputeInstanceID {
		return "", errDSGAPrewarmOwnerPending
	}
	if actual := current.Annotations[dsgapi.PrewarmCommandAnnotation]; actual != prior && actual != string(body) {
		return "", errDSGAPrewarmOwnerPending
	}
	if err = authorizeOperation(ctx); err != nil {
		return "", err
	}
	if current.Annotations[dsgapi.PrewarmCommandAnnotation] == string(body) {
		return string(body), nil
	}
	fields := []patch.Operation{
		{Op: patch.OpTest, Path: "/metadata/uid", Value: current.UID},
		{Op: patch.OpTest, Path: "/metadata/resourceVersion", Value: current.ResourceVersion},
		{Op: patch.OpTest, Path: "/metadata/annotations/" + patch.PathEscape(dsgapi.ModeAnnotation), Value: "1:" + binding.Incarnation},
		{Op: patch.OpTest, Path: "/metadata/annotations/" + patch.PathEscape(dsgapi.JournalAnnotation), Value: current.Annotations[dsgapi.JournalAnnotation]},
	}
	if prior != "" {
		fields = append(fields, patch.Operation{Op: patch.OpTest, Path: "/metadata/annotations/" + patch.PathEscape(dsgapi.PrewarmCommandAnnotation), Value: prior})
	}
	fields = append(fields, patch.Operation{Op: patch.OpAdd, Path: "/metadata/annotations/" + patch.PathEscape(dsgapi.PrewarmCommandAnnotation), Value: string(body)})
	mutation, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	after, err := vms.Patch(ctx, binding.Name, types.JSONPatchType, mutation, metav1.PatchOptions{})
	if err != nil {
		return "", errDSGAPrewarmOwnerPending
	}
	next, err := journal.Inspect(after, binding)
	if err != nil || after.Annotations[dsgapi.PrewarmCommandAnnotation] != string(body) ||
		next.State().Owner != state.Owner {
		return "", errDSGAPrewarmOwnerPending
	}
	return string(body), nil
}

// The durable command and qualified journal remain the sources for a readback.
// An unavailable reply has no effect on the held Scheduler or provider budget.
func readDSGAPrewarmOwnerResult(ctx context.Context, vms vmclient.VirtualMachineInterface, binding journal.Binding, raw string, issuer ed25519.PublicKey, now time.Time) (dsgapi.PrewarmOwnerReply, error) {
	var empty dsgapi.PrewarmOwnerReply
	command, digest, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(raw), issuer, now)
	if err != nil || vms == nil || command.Incarnation != binding.Incarnation || command.Command.Instance.VMUID != string(binding.VMUID) {
		return empty, errDSGAPrewarmOwnerPending
	}
	vm, err := vms.Get(ctx, binding.Name, metav1.GetOptions{})
	if err != nil {
		return empty, errDSGAPrewarmOwnerPending
	}
	snapshot, err := journal.Inspect(vm, binding)
	if err != nil || !snapshot.Dispatchable() || vm.Annotations[dsgapi.PrewarmCommandAnnotation] != raw ||
		snapshot.State().Owner.Epoch != command.Command.ExpectedOwnerEpoch {
		return empty, errDSGAPrewarmOwnerPending
	}
	reply, err := dsgapi.DecodePrewarmOwnerReply([]byte(vm.Annotations[dsgapi.PrewarmReplyAnnotation]), command, digest)
	if err != nil || reply.Unconfirmed {
		return empty, errDSGAPrewarmOwnerPending
	}
	original, err := snapshot.Prewarm()
	if err != nil || original == nil || original.Intent.Key != *command.Command.Key ||
		command.OriginalOrigin != "" && original.Intent.Origin != command.OriginalOrigin ||
		reply.Checkpoint != nil && *reply.Checkpoint != *original {
		return empty, errDSGAPrewarmOwnerPending
	}
	return reply, nil
}

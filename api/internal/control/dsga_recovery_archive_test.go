package control

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func recoveryEvidenceFixture(t *testing.T) (*os.Root, recoveryReservation, recoveryArchiveIndex, []byte) {
	t.Helper()
	path := t.TempDir()
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := recoveryPrivateRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	r, a, _ := recoveryReceiptFixture(recoveryInputForTest())
	before := []byte(`{"sequence":"4294967296"}`)
	a.Original.Journal = digest(string(before))
	r.Plan = a.Original.plan(r.Selector)
	r.Archive = a.fingerprint()
	return root, r, a, before
}

func TestRecoveryArchivePrivateInput(t *testing.T) {
	g := recoveryInputForTest()
	raw, _ := json.Marshal(g)
	body, _ := json.Marshal(recoveryCapture{Generation: raw, Operation: "op_restore", Request: "req_restore"})
	got, _, err := parseRecoveryCapture("operator_a", body)
	if err != nil || got != g {
		t.Fatal("capture")
	}
	for _, bad := range [][]byte{
		bytes.Replace(body, []byte("op_restore"), []byte(g.Operation), 1),
		bytes.Replace(body, []byte("{"), []byte(`{"actor":"other",`), 1),
		bytes.Replace(body, []byte("{"), []byte(`{"operation_id":"same",`), 1),
		bytes.Replace(body, []byte("{"), []byte(`{"archive":{},`), 1),
	} {
		if _, _, err := parseRecoveryCapture("operator_a", bad); err == nil {
			t.Fatal("unbound selector")
		}
	}
}

func TestRecoveryArchiveExclusiveWrite(t *testing.T) {
	root, r, a, before := recoveryEvidenceFixture(t)
	if persistRecoveryEvidence(root, r, a, append(bytes.Clone(before), '\n')) == nil {
		t.Fatal("preimage changed")
	}
	if err := persistRecoveryEvidence(root, r, a, before); err != nil {
		t.Fatal(err)
	}
	if persistRecoveryEvidence(root, r, a, before) == nil {
		t.Fatal("reopened")
	}
	got, err := loadRecoveryEvidence(root, r, a)
	if err != nil || !bytes.Equal(got, before) {
		t.Fatal("original bytes")
	}
	r.Actor = "someone_else"
	if _, err := loadRecoveryEvidence(root, r, a); err == nil {
		t.Fatal("actor changed")
	}
}

func TestRecoveryArchiveIncomplete(t *testing.T) {
	root, r, a, before := recoveryEvidenceFixture(t)
	if persistRecoveryEvidence(root, r, a, before) != nil {
		t.Fatal("archive")
	}
	if err := root.Remove(r.Plan + "/before.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRecoveryEvidence(root, r, a); err == nil {
		t.Fatal("missing evidence")
	}
	if !recoveryWriteFile(root, r.Plan+"/before.json", append(bytes.Clone(before), '\n')) {
		t.Fatal("write")
	}
	if _, err := loadRecoveryEvidence(root, r, a); err == nil {
		t.Fatal("altered evidence")
	}
}

func TestRecoveryArchiveRejectPublicOrLinked(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "archive")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "other")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := recoveryPrivateRoot(link); err == nil {
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(dir, 0750); err != nil {
		t.Fatal(err)
	}
	if _, err := recoveryPrivateRoot(dir); err == nil {
		t.Fatal("group readable")
	}
}

func TestRecoveryArchiveInspectorBoundary(t *testing.T) {
	_, _, a, before := recoveryEvidenceFixture(t)
	b := a
	b.Original.Sequence++
	b.Original.Journal = digest("new state")
	raw, err := recoveryInspectionBody(a, b, before)
	var data struct {
		Original, Current recoveryOwnerBinding
		Before            []byte `json:"before_base64"`
	}
	if err != nil || json.Unmarshal(raw, &data) != nil || data.Original != a.Original || data.Current != b.Original || !bytes.Equal(data.Before, before) {
		t.Fatal("inspection bytes")
	}
	if _, err := recoveryInspectionBody(a, a, before); err == nil {
		t.Fatal("no progress")
	}
	if _, err := recoveryInspectionBody(a, b, append(bytes.Clone(before), '\n')); err == nil {
		t.Fatal("wrong journal")
	}
	for _, change := range []func(*recoveryArchiveIndex){
		func(v *recoveryArchiveIndex) { v.Original.Epoch++ },
		func(v *recoveryArchiveIndex) { v.Original.Boot++ },
		func(v *recoveryArchiveIndex) { v.Lease = "replacement" },
		func(v *recoveryArchiveIndex) { v.Runner = "replacement" },
		func(v *recoveryArchiveIndex) { v.Policy = digest("changed") },
	} {
		x := b
		change(&x)
		if _, err := recoveryInspectionBody(a, x, before); err == nil {
			t.Fatal("replaced Owner or runtime")
		}
	}
}

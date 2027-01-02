package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
)

// Only a trusted installer may supply a generation. No journal, plan, actor,
// path or Owner selector is accepted from the archive request.
type recoveryCapture struct {
	Generation json.RawMessage `json:"generation"`
	Operation  string          `json:"operation_id"`
	Request    string          `json:"request_id"`
}

func parseRecoveryCapture(actor string, raw []byte) (recoveryGeneration, recoveryCapture, error) {
	var in recoveryCapture
	if dsgapi.UnmarshalObjectBounded(raw, &in, RecoveryTransitionMaxBytes, 48) != nil {
		return recoveryGeneration{}, recoveryCapture{}, errRecoveryReserved
	}
	g, err := parseRecoveryGeneration(in.Generation)
	if err != nil || in.Operation == g.Operation {
		return recoveryGeneration{}, recoveryCapture{}, errRecoveryReserved
	}
	for _, id := range []string{actor, in.Operation, in.Request} {
		if dsgapi.ValidateID(id, "recovery identity") != nil {
			return recoveryGeneration{}, recoveryCapture{}, errRecoveryReserved
		}
	}
	return g, in, nil
}

func recoveryArchiveBody(r recoveryReservation, index recoveryArchiveIndex) ([]byte, error) {
	g, err := json.Marshal(r.Generation)
	if err != nil {
		return nil, errRecoveryReserved
	}
	a, err := json.Marshal(index)
	if err != nil {
		return nil, errRecoveryReserved
	}
	raw, err := json.Marshal(recoveryTransition{Generation: g, Index: a, Operation: r.Operation, Request: r.Request, Plan: r.Plan, Selector: r.Selector})
	parsed, archived, _, check := parseRecoveryTransition("reserve", r.Actor, raw)
	if err != nil || check != nil || parsed != r || archived != index {
		return nil, errRecoveryReserved
	}
	return raw, nil
}

// Always use a new private directory on the installer's durable volume.
// A partial write cannot be resumed as a fresh claim. Nothing is overwritten.
func recoveryPrivateRoot(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errRecoveryReserved
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errRecoveryReserved
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errRecoveryReserved
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, errRecoveryReserved
	}
	return root, nil
}

func recoverySyncDir(root *os.Root, path string) bool {
	f, err := root.Open(path)
	if err != nil {
		return false
	}
	err = f.Sync()
	return f.Close() == nil && err == nil
}

func recoveryFile(root *os.Root, name string, limit int) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0400 || info.Size() < 1 || info.Size() > int64(limit) {
		return nil, errRecoveryReserved
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, errRecoveryReserved
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, errRecoveryReserved
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errRecoveryReserved
	}
	return data, nil
}

func recoveryWriteFile(root *os.Root, name string, data []byte) bool {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0400)
	if err != nil {
		return false
	}
	n, writeErr := f.Write(data)
	ok := writeErr == nil && n == len(data) && f.Sync() == nil
	if f.Close() != nil || !ok {
		return false
	}
	actual, err := recoveryFile(root, name, len(data))
	return err == nil && bytes.Equal(actual, data)
}

func persistRecoveryEvidence(root *os.Root, r recoveryReservation, index recoveryArchiveIndex, before []byte) error {
	body, err := recoveryArchiveBody(r, index)
	original, marshalErr := json.Marshal(index.Original)
	if err != nil || marshalErr != nil || len(before) > journal.MaxRawBytes || digest(string(before)) != index.Original.Journal {
		return errRecoveryReserved
	}
	dir := r.Plan
	if root.Mkdir(dir, 0700) != nil || !recoverySyncDir(root, ".") ||
		!recoveryWriteFile(root, dir+"/before.json", before) ||
		!recoveryWriteFile(root, dir+"/original.json", original) ||
		!recoveryWriteFile(root, dir+"/actor.sha256", []byte(digest(r.Actor))) ||
		!recoverySyncDir(root, dir) ||
		!recoveryWriteFile(root, dir+"/transition.json", body) || !recoverySyncDir(root, dir) {
		return errRecoveryReserved
	}
	return nil
}

func loadRecoveryEvidence(root *os.Root, r recoveryReservation, index recoveryArchiveIndex) ([]byte, error) {
	body, err := recoveryArchiveBody(r, index)
	if err != nil {
		return nil, errRecoveryReserved
	}
	info, err := root.Lstat(r.Plan)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errRecoveryReserved
	}
	original, err := json.Marshal(index.Original)
	if err != nil {
		return nil, errRecoveryReserved
	}
	for name, want := range map[string][]byte{"original.json": original, "actor.sha256": []byte(digest(r.Actor)), "transition.json": body} {
		got, err := recoveryFile(root, r.Plan+"/"+name, len(want))
		if err != nil || !bytes.Equal(got, want) {
			return nil, errRecoveryReserved
		}
	}
	before, err := recoveryFile(root, r.Plan+"/before.json", journal.MaxRawBytes)
	if err != nil || digest(string(before)) != index.Original.Journal {
		return nil, errRecoveryReserved
	}
	return before, nil
}

func (s *server) captureRecovery(ctx context.Context, root *os.Root, actor string, raw []byte) (string, error) {
	g, in, err := parseRecoveryCapture(actor, raw)
	if err != nil {
		return "", errRecoveryReserved
	}
	snap, err := s.readRecoveryOwner(ctx, g)
	if err != nil || snap.state.ServiceClosure == nil {
		return "", errRecoveryReserved
	}
	c := snap.state.ServiceClosure
	if ro := c.Reopen; ro != nil {
		if ro.Closing == nil || ro.Closing.Close == nil {
			return "", errRecoveryReserved
		}
		c = ro.Closing.Close
	}
	_, _, _, selector := c.Selection()
	index := snap.index
	r := recoveryReservation{Generation: g, Operation: in.Operation, Request: in.Request, Actor: actor, Plan: index.Original.plan(selector), Selector: selector, Archive: index.fingerprint()}
	if !snap.admits(r, index, time.Now()) {
		return "", errRecoveryReserved
	}
	before, err := json.Marshal(&snap.state)
	if err != nil || ctx.Err() != nil || persistRecoveryEvidence(root, r, index, before) != nil {
		return "", errRecoveryReserved
	}
	return "archived", nil
}

// This is input to the independently executing Owner inspector, not proof
// of a completed dispatch. The inspector and the settlement path re-read it.
func recoveryInspectionBody(index, current recoveryArchiveIndex, before []byte) ([]byte, error) {
	after := current.Original
	if digest(string(before)) != index.Original.Journal || after.Sequence <= index.Original.Sequence ||
		after.Journal == index.Original.Journal || !recoveryDigestValid(after.Journal) {
		return nil, errRecoveryReserved
	}
	current.Original.Journal = index.Original.Journal
	current.Original.Sequence = index.Original.Sequence
	if current != index {
		return nil, errRecoveryReserved
	}
	return json.Marshal(struct {
		Original recoveryOwnerBinding `json:"original"`
		Current  recoveryOwnerBinding `json:"current"`
		Before   []byte               `json:"before_base64"`
	}{index.Original, after, before})
}

// RunArchivedRecovery keeps the canonical preimage and inspector request on
// the private installation volume. Never return either in command output.
func RunArchivedRecovery(ctx context.Context, dsn, mode, actor, path string, raw []byte) (string, error) {
	if dsn == "" || ctx.Err() != nil {
		return "", errRecoveryReserved
	}
	root, err := recoveryPrivateRoot(path)
	if err != nil {
		return "", errRecoveryReserved
	}
	defer root.Close()
	var r recoveryReservation
	var index recoveryArchiveIndex
	var before []byte
	if mode != "archive" {
		inputMode := mode
		if mode == "prepare-inspection" {
			inputMode = "claim"
		}
		r, index, _, err = parseRecoveryTransition(inputMode, actor, raw)
		if err != nil {
			return "", errRecoveryReserved
		}
		before, err = loadRecoveryEvidence(root, r, index)
		if err != nil {
			return "", errRecoveryReserved
		}
		if mode != "prepare-inspection" {
			return TransitionDSGARecovery(ctx, dsn, mode, actor, raw)
		}
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return "", errRecoveryReserved
	}
	defer db.Close()
	kube, err := newKubeClient()
	if err != nil {
		return "", errRecoveryReserved
	}
	s := &server{db: db, kube: kube}
	if mode == "archive" {
		return s.captureRecovery(ctx, root, actor, raw)
	}
	if s.checkRecoveryAttempt(ctx, r) != nil {
		return "", errRecoveryReserved
	}
	snap, err := s.readRecoveryOwner(ctx, r.Generation)
	if err != nil || !snap.fresh(time.Now()) || snap.state.ServiceClosure != nil {
		return "", errRecoveryReserved
	}
	body, err := recoveryInspectionBody(index, snap.index, before)
	if err != nil || ctx.Err() != nil || !recoveryWriteFile(root, r.Plan+"/inspect.json", body) || !recoverySyncDir(root, r.Plan) {
		return "", errRecoveryReserved
	}
	return "inspection_prepared", nil
}

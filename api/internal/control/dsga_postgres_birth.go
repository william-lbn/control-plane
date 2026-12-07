package control

import (
	"bytes"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// dsgaPostgresBirth freezes two postmaster ceilings in the original creation
// plan. The Guest admits its memory and process budget independently.
type dsgaPostgresBirth struct {
	ProtocolVersion    uint32 `json:"protocol_version"`
	MaxConnections     uint32 `json:"max_connections"`
	MaxWorkerProcesses uint32 `json:"max_worker_processes"`
}

func (p dsgaPostgresBirth) valid() bool {
	// Keep the five historical superuser-reserved slots and a client slot.
	return p.ProtocolVersion == 1 && p.MaxConnections > 5 && p.MaxConnections <= 100 &&
		p.MaxWorkerProcesses > 0 && p.MaxWorkerProcesses <= 8
}

func (p *dsgaPostgresBirth) clone() *dsgaPostgresBirth {
	if p == nil {
		return nil
	}
	out := *p
	return &out
}

func (p *dsgaPostgresBirth) ceilings() (connections, workers uint32) {
	if p == nil {
		return 100, 8
	}
	return p.MaxConnections, p.MaxWorkerProcesses
}

func (p *dsgaPostgresBirth) covers(original *dsgaPostgresBirth) bool {
	connections, workers := p.ceilings()
	minConnections, minWorkers := original.ceilings()
	return connections >= minConnections && workers >= minWorkers
}

func (p dsgaPostgresBirth) coversFrozen(raw []byte) bool {
	if bytes.Equal(raw, []byte("null")) {
		return p.covers(nil)
	}
	var original dsgaPostgresBirth
	return dsgapi.UnmarshalObject(raw, &original) == nil && original.valid() && p.covers(&original)
}

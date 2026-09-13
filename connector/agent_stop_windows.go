package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/openabstractions/abstraction-facade/go/supervision"
	"golang.org/x/sys/windows"
)

const agentStopEnvironment = "OA_COMFY_OWNED_STOP"

// Generated for a launch and inherited only by its child server. A stale
// connector, attached server or user-writable graph rendezvous has no key.
func agentStopKey() string {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(key[:])
}

type nativeAgentStop struct {
	channel *nodeChannel
	id      string
	answer  chan byte
}

// The stops the connector asks the node for over the verified node channel
// (node/oa_appmodel_bridge.py serve_channel). An agent's and the person's stop
// carry the launch's key: {"type":"agent_stop"|"person_stop","id","key"}.
// Comfy Desktop's takeover is {"type":"takeover","id"}: any connector that
// verified the served process against OA's start record sends it, and the
// node accepts it only in a server OA started. Each answers
// {"type":"agent_stop_result","id","outcome"}.
const (
	agentStopMessage  = "agent_stop"
	personStopMessage = "person_stop"
	takeoverMessage   = "takeover"
)

// requestNodeStop sends one stop message and answers A requested, P person
// using it, U unavailable or T uncertain.
func (b *nativeGraphBridge) requestNodeStop(kind, key string) byte {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := agentStopKey()
	b.mu.Lock()
	c, check := b.channel, b.check
	if id == "" || (key == "") != (kind == takeoverMessage) || c == nil || check == nil || b.stopPending != nil {
		b.mu.Unlock()
		return 'U'
	}
	request := &nativeAgentStop{channel: c, id: id, answer: make(chan byte, 1)}
	b.stopPending = request
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.stopPending = nil
		b.mu.Unlock()
	}()
	if check() != nil {
		return 'U'
	}
	message := map[string]string{"type": kind, "id": id}
	if key != "" {
		message["key"] = key
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return 'U'
	}
	if c.write(ctx, raw) != nil {
		return 'T'
	}
	select {
	case status := <-request.answer:
		return status
	case <-ctx.Done():
		return 'T'
	}
}

func (b *nativeGraphBridge) agentStopResult(c *nodeChannel, id, outcome string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := b.stopPending
	if pending != nil && pending.channel == c && pending.id == id {
		status := byte('T')
		switch outcome {
		case "requested":
			status = 'A'
		case "person_using":
			status = 'P'
		case "unavailable":
			status = 'U'
		}
		select {
		case pending.answer <- status:
		default:
		}
	}
}

func (h *host) bindAgentStop(pid int, key string) func() {
	h.mu.Lock()
	h.stopPID, h.stopKey = pid, key
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		h.stopPID, h.stopKey = 0, ""
		if h.stopAccepted == pid {
			h.stopAccepted = 0
		}
		h.mu.Unlock()
	}
}

// requestAgentStop is an agent's backend.stop: the node refuses it while the
// person uses ComfyUI.
func (h *host) requestAgentStop() byte { return h.requestStop(agentStopMessage) }

// requestPersonStop is the person's Stop in OA's Panel: the node drains its
// queue and ends with no in-use refusal.
func (h *host) requestPersonStop() byte { return h.requestStop(personStopMessage) }

func (h *host) requestStop(kind string) byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.served == nil || !h.owned || h.served.PID != h.stopPID || h.stopKey == "" {
		return 'U'
	}
	status := h.graph.requestNodeStop(kind, h.stopKey)
	if status == 'A' {
		h.stopAccepted = h.stopPID
	}
	return status
}

// requestTakeover tells the node of the served OA-started process pid that
// Comfy Desktop runs the install now. It answers whether the node accepted.
func (h *host) requestTakeover(pid int) bool {
	accepted := h.graph.requestNodeStop(takeoverMessage, "") == 'A'
	if accepted {
		h.mu.Lock()
		h.stopAccepted = pid
		h.mu.Unlock()
	}
	return accepted
}

// takeStopAccepted reports whether the node of process pid accepted a stop,
// and forgets it.
func (h *host) takeStopAccepted(pid int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	accepted := pid != 0 && h.stopAccepted == pid
	h.stopAccepted = 0
	return accepted
}

// A portable start uses the same Panel record as a persistent Desktop start.
// The job supplies the exact process occurrence before either stop is offered.
func (h *host) recordPortableStart(p *supervision.Process, r listening) error {
	if h.folders.Local == "" {
		return errors.New("the account's start record folder is unavailable")
	}
	record := startedRecord{V: 1, Application: comfyApplication, Title: "ComfyUI",
		StartedUnixMs: p.StartTime().UnixMilli(), Port: r.Port}
	ids := []int{p.PID()}
	if r.PID != ids[0] {
		ids = append(ids, r.PID)
	}
	for _, pid := range ids {
		created, alive := liveProcess(pid)
		stamp := windows.Filetime{LowDateTime: uint32(created), HighDateTime: uint32(created >> 32)}
		held, err := p.Contains(pid, time.Unix(0, stamp.Nanoseconds()))
		if !alive || err != nil || !held {
			return errors.New("the portable ComfyUI process is outside the owned start")
		}
		record.Processes = append(record.Processes, startedProcess{PID: pid, Created: strconv.FormatUint(created, 10)})
	}
	return writeStarted(h.folders.Local, record)
}

func publishStarted(local string, record startedRecord, occurrence func(int) (uint64, bool)) error {
	return supervision.PublishStartRecord(startedFile(local, record.Application), supervision.StartRecord(record),
		func(process startedProcess) bool {
			created, alive := occurrence(process.PID)
			return alive && strconv.FormatUint(created, 10) == process.Created
		})
}

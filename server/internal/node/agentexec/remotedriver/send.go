package remotedriver

import (
	"context"
	"encoding/json"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/proto"
)

// sendWire is the flat session.send request, the one place in the node that knows its field names. session_id and text
// are always present, every other field only when the request says it: omitzero sends an empty value that is not nil.
type sendWire struct {
	WakeOnSend        bool                      `json:"a2a_wake_on_send,omitempty"`
	Assistant         bool                      `json:"assistant,omitempty"`
	WriteSandbox      []string                  `json:"assistant_sandbox,omitempty"`
	AssistantSession  string                    `json:"assistant_session_id,omitempty"`
	WriteBoundary     *bool                     `json:"assistant_write_boundary,omitempty"`
	WriteGeneration   int64                     `json:"assistant_write_generation,omitempty"`
	WriteProfile      string                    `json:"assistant_write_profile,omitempty"`
	BuiltinTools      []string                  `json:"builtin_tools,omitzero"`
	Channel           *agentexec.ChannelSpec    `json:"channel,omitempty"`
	ClientMsgID       *string                   `json:"client_msg_id,omitempty"`
	CompactOnly       bool                      `json:"compact_only,omitempty"`
	Compaction        string                    `json:"compaction_generation,omitempty"`
	Context           string                    `json:"context,omitempty"`
	Effort            string                    `json:"effort,omitempty"`
	EnforceReadonly   bool                      `json:"enforce_readonly,omitempty"`
	Env               map[string]string         `json:"env,omitzero"`
	FallbackEffort    string                    `json:"fallback_effort,omitempty"`
	FallbackModel     string                    `json:"fallback_model,omitempty"`
	GuestPolicy       *agentexec.GuestPolicy    `json:"guest_policy,omitempty"`
	GuestToken        string                    `json:"guest_token,omitempty"`
	Images            []proto.Image             `json:"images,omitempty"`
	InboxPolicy       *agentexec.InboxPolicy    `json:"inbox_policy,omitempty"`
	Lang              string                    `json:"lang,omitempty"`
	MemoryDir         *string                   `json:"memory_dir,omitempty"`
	MemoryRules       string                    `json:"memory_instructions,omitempty"`
	MessageSource     *proto.MessageSource      `json:"message_source,omitempty"`
	Mode              string                    `json:"mode,omitempty"`
	Model             string                    `json:"model,omitempty"`
	NativeChannel     bool                      `json:"native_channel,omitempty"`
	OnceID            assistantwire.RelayOnceID `json:"once_id,omitempty"`
	Opening           *agentexec.Opening        `json:"opening,omitempty"`
	Orchestrator      *proto.OrchestratorConfig `json:"orchestrator,omitempty"`
	Origin            *string                   `json:"origin,omitempty"`
	OriginToken       string                    `json:"origin_token,omitempty"`
	PermissionMode    string                    `json:"permission_mode,omitempty"`
	ReadonlySandbox   []string                  `json:"readonly_sandbox,omitzero"`
	RequireCompaction string                    `json:"require_compaction_generation,omitempty"`
	RequireIdle       bool                      `json:"require_idle,omitempty"`
	RestartWorker     bool                      `json:"restart_worker,omitempty"`
	SessionID         string                    `json:"session_id"`
	Profile           string                    `json:"session_profile,omitempty"`
	SilentCompaction  bool                      `json:"silent_compaction,omitempty"`
	Steer             bool                      `json:"steer,omitempty"`
	Supervision       *string                   `json:"supervision_instructions,omitempty"`
	Text              string                    `json:"text"`
}

func newSendWire(b agentexec.Binding, r agentexec.SendRequest) sendWire {
	w := sendWire{
		SessionID: string(b.SessionID), Text: r.Text, Images: r.Images, OnceID: r.OnceID,
		Steer: r.Steer, WakeOnSend: r.WakeOnSend,
		Model: r.Model, Effort: r.Effort, Orchestrator: r.Orchestrator,
		FallbackModel: r.FallbackModel, FallbackEffort: r.FallbackEffort,
		Mode: r.Mode, PermissionMode: r.PermissionMode,
		EnforceReadonly: r.EnforceReadonly, ReadonlySandbox: r.ReadonlySandbox,
		Channel: r.Channel, NativeChannel: r.NativeChannel,
		RequireIdle: r.RequireIdle, RequireCompaction: r.RequireCompaction,
		CompactOnly: r.CompactOnly, SilentCompaction: r.SilentCompaction, Compaction: r.Compaction,
		Assistant: r.Assistant, AssistantSession: r.AssistantSession, Env: r.Env, Context: r.Context, Lang: r.Lang,
		Supervision: r.Supervision, Opening: r.Opening, MemoryDir: r.MemoryDir, MemoryRules: r.MemoryRules,
		Profile: r.Profile, BuiltinTools: r.BuiltinTools, RestartWorker: r.RestartWorker,
		Origin: r.Origin, OriginToken: r.OriginToken, InboxPolicy: r.InboxPolicy,
		MessageSource: r.Source,
	}
	if id := string(r.ClientMsgID); id != "" || r.EmptyID {
		w.ClientMsgID = &id
	}
	if r.Writes != nil {
		w.WriteBoundary, w.WriteSandbox = &r.Writes.Active, r.Writes.Sandbox
		w.WriteProfile, w.WriteGeneration = r.Writes.Profile, r.Writes.Generation
	}
	if r.Guest != nil {
		w.GuestToken, w.GuestPolicy = r.Guest.Token, &r.Guest.Policy
	}
	return w
}

// Send implements agentexec.Sender. Like Interrupt it neither checks the capability nor classifies the error. It asks
// once: an error leaves it to the caller whether the message may go again.
func (d *Driver) Send(ctx context.Context, b agentexec.Binding, req agentexec.SendRequest) (agentexec.SendAnswer, error) {
	method := methodSend
	if req.Unseen {
		method = methodSendUnseen
	}
	var answer json.RawMessage
	if err := d.conn.Call(ctx, method, newSendWire(b, req), &answer); err != nil {
		return agentexec.SendAnswer{}, err
	}
	return sendAnswer(answer), checkSendAnswer(req.Reading, answer)
}

// checkSendAnswer is the error of an answer that a caller who reads strictly cannot read.
func checkSendAnswer(reading agentexec.AnswerReading, answer json.RawMessage) error {
	if len(answer) == 0 {
		return nil
	}
	switch reading {
	case agentexec.ReadCompaction:
		return json.Unmarshal(answer, &struct {
			Queued         bool   `json:"queued"`
			PermissionMode string `json:"permission_mode"`
		}{})
	case agentexec.ReadAcknowledged:
		return json.Unmarshal(answer, &struct {
			OK     bool `json:"ok"`
			Queued bool `json:"queued"`
		}{})
	default:
		return nil
	}
}

// sendAnswer reads a session.send reply, each part by itself: one that cannot be read does not hide the others. Only a
// flag that is exactly true is set, and an accepted message is never a failed one, also when the runtime says ok:false.
func sendAnswer(answer json.RawMessage) agentexec.SendAnswer {
	said := agentexec.SendAnswer{Outcome: agentexec.SendDelivered}
	var flags map[string]json.RawMessage
	if json.Unmarshal(answer, &flags) != nil {
		return said
	}
	is := func(flag string) bool { return string(flags[flag]) == "true" }
	if is("queued") {
		said.Outcome = agentexec.SendQueued
	}
	said.QueuedDurable, said.ContextReset = is("queued_durable"), is("context_reset")
	var mode struct {
		PermissionMode string `json:"permission_mode"`
	}
	if json.Unmarshal(answer, &mode) == nil {
		said.PermissionMode = mode.PermissionMode
	}
	var router struct {
		RouterIsolated bool `json:"router_isolated"`
		Session        struct {
			RouterIsolated bool `json:"router_isolated"`
		} `json:"session"`
	}
	if json.Unmarshal(answer, &router) == nil {
		said.RouterIsolated = router.RouterIsolated || router.Session.RouterIsolated
	}
	var clock struct {
		Timing map[string]float64 `json:"timing"`
	}
	if json.Unmarshal(answer, &clock) == nil {
		said.Timing = clock.Timing
	}
	return said
}

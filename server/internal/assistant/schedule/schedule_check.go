package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

type RoutineCheck struct {
	proto.RoutineCheckParams
	OnError string `json:"on_error,omitempty"`
}

func canonicalRoutineCheck(check *RoutineCheck) ([]byte, error) {
	// Marshaling the complete struct includes every execution-affecting field.
	// A nil check stays "null" and can never compare equal to a non-nil one.
	return json.Marshal(check)
}

func sameRoutineCheck(a, b *RoutineCheck) bool {
	aKey, aErr := canonicalRoutineCheck(a)
	bKey, bErr := canonicalRoutineCheck(b)
	return aErr == nil && bErr == nil && bytes.Equal(aKey, bKey)
}

func ParseRoutineCheck(raw json.RawMessage) (*RoutineCheck, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	check := &RoutineCheck{RoutineCheckParams: proto.RoutineCheckParams{Timeout: proto.RoutineCheckDefaultTimeout}}
	if err := json.Unmarshal(raw, check); err != nil {
		return nil, err
	}
	if strings.TrimSpace(check.Command) == "" || len(check.Command) > proto.RoutineCheckMaxCommand ||
		strings.ContainsRune(check.Command, 0) {
		return nil, errors.New("run_if.command must be non-empty and at most 4096 bytes")
	}
	if check.Timeout < 1 || check.Timeout > proto.RoutineCheckMaxTimeout {
		return nil, fmt.Errorf("run_if.timeout_s must be between 1 and %d", proto.RoutineCheckMaxTimeout)
	}
	switch check.OnError {
	case "", "run", "skip":
		return check, nil
	default:
		return nil, errors.New("run_if.on_error must be run or skip")
	}
}

func (c *Component) ApproveRoutineCheck(ctx context.Context, machine, self string, check *RoutineCheck) (bool, error) {
	if check == nil {
		return false, errors.New("missing run_if")
	}
	input, err := canonicalRoutineCheck(check)
	if err != nil {
		return false, err
	}
	if risk, _ := autonomy.ClassifyParkWatchCommand(check.Command); risk == "forbidden" {
		return false, errors.New("forbidden run_if")
	} else if risk == "low" {
		return true, nil
	}
	return c.routineChecks.Wait(ctx, machine, self, string(input), c.host.SettingCardWait(), func(ctx context.Context) (bool, error) {
		now := time.Now().UTC()
		reply, err := c.host.Ask(ctx, proto.Interaction{
			ID: "ix_" + randomHex(6), MachineID: machine, SessionID: self, Kind: proto.IxPermission,
			ToolName: "schedule_routine", ToolInput: input, SessionTitle: "Persona",
			DecisionClass: proto.DecisionDirection,
			Summary:       i18n.T(c.host.Lang(ctx), "assistant-schedule.run_if_approval"),
			CreatedAt:     now, ExpiresAt: now.Add(c.host.SettingCardWait()),
		})
		return reply.UserAllowed() || autonomy.IsAutonomousRoutineCheckAllowed(reply), err
	})
}

// checkRoutine returns the log entry and whether the scheduled run should be skipped.
func (c *Component) checkRoutine(ctx context.Context, t Task) (string, bool) {
	machine := t.ExecutionMachineID
	if machine == "" {
		machine = t.RunMachineID
	}
	if machine == "" {
		machine = c.host.SettingsMachineID(ctx)
		if t.SessionID != "" {
			machine = t.MachineID
		}
	}
	l := c.host.Lang(ctx)
	cctx, cancel := context.WithTimeout(ctx, time.Duration(t.RunIf.Timeout+3)*time.Second)
	defer cancel()
	result := proto.RoutineCheckResult{ExitCode: -1}
	call := c.host.Call
	if c.host.NodeLayer() {
		call = c.host.NodeCall
	}
	err := call(cctx, machine, proto.MethodRoutineCheck, t.RunIf.RoutineCheckParams, &result)
	if err == nil {
		switch result.ExitCode {
		case 0:
			return "", false
		case 1:
			if result.Reason != "" {
				return result.Reason, true
			}
			return i18n.T(l, "assistant-schedule.run_if_skipped"), true
		default:
			err = fmt.Errorf("exit %d", result.ExitCode)
			if result.Reason != "" {
				err = fmt.Errorf("%w: %s", err, result.Reason)
			}
		}
	}
	return i18n.T(l, "assistant-schedule.run_if_failed", i18n.Args{"error": err.Error()}), t.RunIf.OnError == "skip"
}

// CheckExternalWatch evaluates a watch rule's optional owner-approved run_if command on the node
// before any notification, auto-reply, or model wake. Exit 0 proceeds; exit 1 always skips silently;
// unexpected failures (other exit codes, timeout, or unreachable node) skip by default and proceed
// only when on_error is explicitly set to "run".
func (c *Component) CheckExternalWatch(ctx context.Context, watch w.ExternalWatch) bool {
	if watch.RunIf == nil || strings.TrimSpace(watch.RunIf.Command) == "" {
		return true
	}
	machine := string(watch.MachineID)
	if machine == "" {
		machine = c.host.SettingsMachineID(ctx)
	}
	timeout := watch.RunIf.Timeout
	if timeout < 1 {
		timeout = proto.RoutineCheckDefaultTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeout+3)*time.Second)
	defer cancel()
	result := proto.RoutineCheckResult{ExitCode: -1}
	call := c.host.Call
	if c.host.NodeLayer() {
		call = c.host.NodeCall
	}
	err := call(cctx, machine, proto.MethodRoutineCheck, proto.RoutineCheckParams{
		Command: watch.RunIf.Command,
		Timeout: timeout,
	}, &result)
	if err == nil {
		switch result.ExitCode {
		case 0:
			return true
		case 1:
			c.host.Logf("inbox: external watch %s skipped by run_if (exit 1: %s)", watch.ID, result.Reason)
			return false
		default:
			err = fmt.Errorf("exit %d", result.ExitCode)
			if result.Reason != "" {
				err = fmt.Errorf("%w: %s", err, result.Reason)
			}
		}
	}
	if watch.RunIf.OnError == w.ExternalWatchRunIfErrorRun {
		c.host.Logf("inbox: external watch %s run_if failed (%v); proceeding because on_error=run", watch.ID, err)
		return true
	}
	c.host.Logf("inbox: external watch %s skipped by run_if error (%v)", watch.ID, err)
	return false
}

// CheckExternalWatchWithReceipt checks whether (watch.ID, eventKey) already has a persisted hit
// receipt before evaluating watch.RunIf. This avoids re-running potentially stateful run_if
// commands on outbox retries or mixed immediate/delayed deadlines while keeping run_if skips
// free of hit receipts (preserving one_shot watches) and leaving atomic claim to the caller.
func (c *Component) CheckExternalWatchWithReceipt(
	ctx context.Context,
	watch w.ExternalWatch,
	eventKey string,
	hasHit func(context.Context, w.ExternalWatchID, string) (bool, error),
) (bool, error) {
	if watch.RunIf == nil || strings.TrimSpace(watch.RunIf.Command) == "" {
		return true, nil
	}
	alreadyClaimed, err := hasHit(ctx, watch.ID, eventKey)
	if err != nil || alreadyClaimed {
		return false, err
	}
	return c.CheckExternalWatch(ctx, watch), nil
}

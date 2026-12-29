package models

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

// SuccessorRecheckWait bounds how long a stopped task's next agent waits for the recheck of the launcher it was
// refused for, as it is right after a start there failed. The shortest client wait for the message that asked for the
// agent is Android's 15 s read timeout for POST /api/v1/assistant/conversations/{id}/route, and a recheck that passes
// late is followed in the same request by a second resolve and the start itself, so the wait keeps about half of that
// for them: a reply past the client's timeout would show the message as failed while the agent has it, and a resend
// (the route has no dedup key) would send it twice. Past the wait the message is refused as being rechecked and the
// recheck runs on, so the next message has its result.
const SuccessorRecheckWait = 7 * time.Second

// startRecheckable reports whether a probe can settle r. Terminal-only failures clear only with a real start, and a
// sign-in or a usage limit keeps its own check interval, so a start refused for one of those stays refused.
func startRecheckable(r LauncherHealth) bool {
	return r.Unusable() && r.State != HealthNotLoggedIn && r.Kind != ErrKindNotInTerminal && r.Kind != ErrKindTerminalReview && r.Kind != ErrKindUsageLimit && !r.AgyQuota()
}

// freshStartFailureLocked reports, with the health book's lock held, whether r is a start's failure that no recheck has
// settled yet: its recheck is still running, or it came after the last one was claimed (inside HealthRecheckThrottle
// the start could not claim its own).
func (c *Component) freshStartFailureLocked(r LauncherHealth, key string) bool {
	return r.Source == HealthSourceStart && (c.health.Recheck[key] != nil || r.CheckedAt.After(c.health.RecheckAt[key]))
}

func (c *Component) freshStartFailure(r LauncherHealth, machine, launcher string) bool {
	c.health.Mu.Lock()
	defer c.health.Mu.Unlock()
	return c.freshStartFailureLocked(r, HealthKey(machine, launcher))
}

// Resolve the refused pair after substitutions. A role can also have passed
// over other candidates because their starts failed on this same computer.
func successorRechecks(d ExecDecl, detail assistantwire.LaunchFailureDetail, selected, runtime string, pick *TierPick) []string {
	if detail.BlockReason != "unhealthy" {
		return nil
	}
	runtime = cmp.Or(detail.Runtime, runtime)
	if alias, ok := d.Alias(selected); !ok || alias.Spec.Channel != detail.Channel || runtime != "" && alias.Spec.Runtime != runtime {
		selected = d.launcherFor(runtime, detail.Channel)
	}
	var names []string
	if selected != "" {
		names = append(names, selected)
	}
	if pick != nil && !pick.Bypass {
		for _, check := range pick.Checks {
			if check.Index != pick.Candidate && check.startFailed && !check.familyExcluded && check.QuotaReset.IsZero() && !slices.Contains(names, check.Launcher) {
				names = append(names, check.Launcher)
			}
		}
	}
	return names
}

// A cleared launcher can be retried immediately. Otherwise join or claim
// only the recheck of a fresh start failure, even inside the throttle.
func (c *Component) claimRefusedStart(ctx context.Context, machine, launcher string) (rc *HealthRecheck, retry bool) {
	r, bad := c.LauncherUnusable(ctx, machine, launcher)
	if !bad || !startRecheckable(r) || !c.freshStartFailure(r, machine, launcher) {
		return nil, !bad
	}
	key := HealthKey(machine, launcher)
	rc, run, observed := c.claimHealthRecheck(ctx, machine, launcher, 0, func(cur LauncherHealth) bool {
		return startRecheckable(cur) && c.freshStartFailureLocked(cur, key)
	})
	if rc == nil {
		_, bad = c.LauncherUnusable(ctx, machine, launcher)
		return nil, !bad
	}
	if run {
		go c.runHealthRecheck(context.WithoutCancel(ctx), machine, launcher, rc, true, observed)
	}
	return rc, false
}

// All candidates share one deadline. A single recovery lets the ordinary
// resolver choose again. The probes outlive the message and its waiters.
func (c *Component) successorAfterRefusal(ctx context.Context, m assistantwire.Device, err error,
	resolve func() (assistantwire.ResolvedLaunchWire, *TierPick, error)) (assistantwire.ResolvedLaunchWire, *TierPick, error) {
	refusal, ok := errors.AsType[*assistantwire.LaunchRefusalError](err)
	if !ok || refusal.Code != assistantwire.LaunchFailChannelUnavailable || len(refusal.RecheckLaunchers) == 0 {
		return assistantwire.ResolvedLaunchWire{}, nil, err
	}
	wait, cancel := context.WithTimeout(ctx, SuccessorRecheckWait)
	defer cancel()
	done := make(chan string, len(refusal.RecheckLaunchers))
	var pending []string
	for _, name := range refusal.RecheckLaunchers {
		rc, retry := c.claimRefusedStart(ctx, m.ID, name)
		if retry {
			return resolve()
		}
		if rc == nil {
			continue
		}
		pending = append(pending, name)
		go func() {
			select {
			case <-rc.done:
				done <- name
			case <-wait.Done():
			}
		}()
	}
	for len(pending) > 0 {
		select {
		case name := <-done:
			if _, bad := c.LauncherUnusable(ctx, m.ID, name); !bad {
				return resolve()
			}
			i := slices.Index(pending, name)
			pending = slices.Delete(pending, i, i+1)
		case <-wait.Done():
			if ctx.Err() != nil {
				return assistantwire.ResolvedLaunchWire{}, nil, err
			}
			channel := pending[0]
			if alias, found := c.ExecDecl(ctx).Alias(channel); found && alias.Spec.Channel != "" {
				channel = alias.Spec.Channel
			}
			return assistantwire.ResolvedLaunchWire{}, nil, &assistantwire.LaunchRefusalError{
				Code: assistantwire.LaunchFailChannelUnavailable,
				Message: i18n.T(c.RequestCtxLang(ctx), "assistant-execution.reason_channel_rechecking",
					i18n.Args{"machine": cmp.Or(m.Name, m.ID), "channel": channel}),
			}
		}
	}
	return assistantwire.ResolvedLaunchWire{}, nil, err
}

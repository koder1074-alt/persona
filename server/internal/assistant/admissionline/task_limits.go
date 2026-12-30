package admissionline

import (
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// machineLimits keeps the existing resource-line methods promoted without exporting an embedded field.
type machineLimits = Limits

// TaskLimits joins resolved machine lines with one start's direction, launcher-group,
// pool and workload policy. Its state is private so application code reads and updates it through methods.
type TaskLimits struct {
	machineLimits
	directionCap      int
	minMemoryExplicit bool
	groups            []GroupCap
	launcher          string
	dynamic           string
	workload          string
	resourceLock      string
}

// NewTaskLimits builds one task-level admission value from resolved machine lines.
func NewTaskLimits(machine Limits, directionCap int, minMemoryExplicit bool, dynamic string) TaskLimits {
	return TaskLimits{machineLimits: machine, directionCap: directionCap, minMemoryExplicit: minMemoryExplicit, dynamic: dynamic}
}

// DirectionCap is this task's direction concurrency line; zero means unlimited.
func (lim TaskLimits) DirectionCap() int { return lim.directionCap }

// WithDirectionCap returns a copy with directionCap as its direction line.
func (lim TaskLimits) WithDirectionCap(directionCap int) TaskLimits {
	lim.directionCap = directionCap
	return lim
}

// Groups returns the launcher-group and execution-pool caps for this start.
func (lim TaskLimits) Groups() []GroupCap { return lim.groups }

// WithGroups replaces the launcher-group and execution-pool caps.
func (lim TaskLimits) WithGroups(groups []GroupCap) TaskLimits {
	lim.groups = groups
	return lim
}

// Launcher is the resolved launcher whose runtime-pool line applies.
func (lim TaskLimits) Launcher() string { return lim.launcher }

// Dynamic is the resolved dynamic-slot mode.
func (lim TaskLimits) Dynamic() string { return lim.dynamic }

// Workload is the declared session class ("" means standard).
func (lim TaskLimits) Workload() string { return lim.workload }

// WithWorkload sets the declared session class.
func (lim TaskLimits) WithWorkload(workload string) TaskLimits {
	lim.workload = workload
	return lim
}

// ResourceLock names the optional host-scoped exclusive lock held for this task.
func (lim TaskLimits) ResourceLock() string { return lim.resourceLock }

// WithResourceLock sets the optional host-scoped exclusive lock.
func (lim TaskLimits) WithResourceLock(lock string) TaskLimits {
	lim.resourceLock = lock
	return lim
}

// WithLauncher resets Groups to launcher's first matching global launcher group; call before adding pool limits.
func (lim TaskLimits) WithLauncher(cfg assistantwire.AdmissionSettings, launcher string) TaskLimits {
	lim.groups = nil
	lim.launcher = strings.TrimSpace(launcher)
	if lim.launcher == "" {
		return lim
	}
	for _, g := range cfg.LauncherGroups {
		matched := false
		for _, name := range g.Launchers {
			if strings.TrimSpace(name) == lim.launcher {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if g.Cap > 0 {
			lim.groups = []GroupCap{GroupCapOf(g)}
		}
		break
	}
	return lim
}

// ForRecommendation applies the automatic-placement memory floor unless the setting explicitly chose one.
func (lim TaskLimits) ForRecommendation(floor int64) TaskLimits {
	if !lim.minMemoryExplicit {
		lim.RaiseMinMemory(floor)
	}
	return lim
}

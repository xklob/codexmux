package monitor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"codexmux/internal/state"
)

type fileObserver struct {
	registry RegistryReader
	pane     ReadOnlyPaneOpener
	cacheMu  sync.Mutex
	cache    map[string]cachedRollout
}

type cachedRollout struct {
	size    int64
	modTime time.Time
	report  RolloutReport
}

const startingLivenessGrace = 30 * time.Second

type sourceReport struct {
	path   string
	report RolloutReport
}

// NewFileObserver returns a passive observer backed by durable registry and
// rollout files. It does not create directories or prune expired records.
func NewFileObserver(registry RegistryReader, pane ReadOnlyPaneOpener) Observer {
	return &fileObserver{registry: registry, pane: pane, cache: make(map[string]cachedRollout)}
}

func (o *fileObserver) Snapshot(ctx context.Context, now time.Time) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	instances, err := o.registry.List()
	if err != nil {
		return Snapshot{}, fmt.Errorf("list managed instances: %w", err)
	}

	var liveSessions map[string]struct{}
	livenessKnown := false
	livenessWarning := ""
	if lister, ok := o.pane.(ReadOnlySessionLister); ok {
		liveSessions, err = lister.LiveSessions(ctx)
		if err != nil {
			livenessWarning = "tmux liveness unavailable"
		} else {
			livenessKnown = true
		}
	}

	result := Snapshot{GeneratedAt: now}
	for _, instance := range instances {
		if !visibleAt(instance, now) {
			continue
		}
		view := o.observeInstance(ctx, instance, now)
		if livenessWarning != "" {
			view.Warnings = appendUnique(view.Warnings, livenessWarning)
		}
		recentlyStarting := instance.Status == state.StatusStarting &&
			!instance.LaunchedAt.IsZero() && now.Sub(instance.LaunchedAt) < startingLivenessGrace
		if livenessKnown && instance.Active() && !recentlyStarting {
			if _, exists := liveSessions[instance.TmuxSession]; !exists {
				view.State = "lost"
				if !instance.UpdatedAt.IsZero() && !instance.LaunchedAt.IsZero() && instance.UpdatedAt.After(instance.LaunchedAt) {
					view.Uptime = instance.UpdatedAt.Sub(instance.LaunchedAt)
				} else {
					view.Uptime = 0
				}
				view.Warnings = appendUnique(view.Warnings, "managed tmux session is absent; registry left unchanged")
			}
		}
		messages, messageErr := o.registry.ListMessages(instance.ID, state.MessageQueued, state.MessageDelivering, state.MessageFailed)
		if messageErr != nil {
			view.Warnings = appendUnique(view.Warnings, "message status unavailable")
		} else {
			for _, message := range messages {
				switch message.Status {
				case state.MessageQueued, state.MessageDelivering:
					view.QueuedMessages++
				case state.MessageFailed:
					view.FailedMessages++
				}
			}
		}
		result.Instances = append(result.Instances, view)
	}
	sort.SliceStable(result.Instances, func(i, j int) bool {
		left, right := result.Instances[i], result.Instances[j]
		leftActive := left.Instance.Active() && left.State != "lost"
		rightActive := right.Instance.Active() && right.State != "lost"
		if leftActive != rightActive {
			return leftActive
		}
		if !left.Instance.LaunchedAt.Equal(right.Instance.LaunchedAt) {
			return left.Instance.LaunchedAt.After(right.Instance.LaunchedAt)
		}
		return left.Instance.Name < right.Instance.Name
	})
	return result, nil
}

func (o *fileObserver) OpenReadOnlyPane(ctx context.Context, instance state.Instance) error {
	if o.pane == nil {
		return ErrReadOnlyPaneUnavailable
	}
	return o.pane.OpenReadOnlyPane(ctx, instance)
}

func (o *fileObserver) observeInstance(ctx context.Context, instance state.Instance, now time.Time) InstanceView {
	view := InstanceView{
		Instance: instance,
		State:    string(instance.Status),
		Uptime:   uptimeAt(instance, now),
		Model:    Unavailable,
		Effort:   Unavailable,
		Current:  Unavailable,
		Agents:   AgentView{ByModel: make(map[string]AgentModelCount)},
	}
	if len(instance.RolloutPaths) == 0 {
		view.Warnings = append(view.Warnings, "rollout telemetry unavailable")
		return view
	}

	var reports []sourceReport
	rolloutsComplete := true
	seenFiles := make(map[string]struct{})
	for _, path := range instance.RolloutPaths {
		if err := ctx.Err(); err != nil {
			view.Warnings = appendUnique(view.Warnings, "monitor refresh canceled")
			break
		}
		clean := filepath.Clean(path)
		if _, exists := seenFiles[clean]; exists {
			continue
		}
		seenFiles[clean] = struct{}{}
		report, err := o.parseRollout(clean)
		if err != nil {
			rolloutsComplete = false
			view.Warnings = appendUnique(view.Warnings, fmt.Sprintf("cannot read rollout %s", SanitizeSummary(filepath.Base(clean))))
			continue
		}
		reports = append(reports, sourceReport{path: clean, report: report})
		view.Warnings = appendUnique(view.Warnings, report.Warnings...)
	}
	if len(reports) == 0 {
		return view
	}

	rootIndex := chooseRoot(reports, instance.CodexSessionID)
	root := reports[rootIndex]
	if root.report.Supported {
		view.Model = displayOrUnavailable(root.report.Model)
		view.Effort = displayOrUnavailable(root.report.Effort)
		view.Current = displayOrUnavailable(root.report.Current)
		view.Recent = append([]string(nil), root.report.Recent...)
		view.ResultExcerpt = root.report.ResultExcerpt
		if instance.Active() && instance.Status != state.StatusStarting {
			if root.report.Active {
				view.State = "working"
			} else {
				view.State = "idle"
			}
		}
	}

	aggregateTokens(&view, instance, reports, rootIndex, rolloutsComplete)
	aggregateAgents(&view, reports, rootIndex)
	return view
}

func (o *fileObserver) parseRollout(path string) (RolloutReport, error) {
	info, err := os.Stat(path)
	if err != nil {
		return RolloutReport{Path: path}, err
	}
	o.cacheMu.Lock()
	defer o.cacheMu.Unlock()
	if cached, exists := o.cache[path]; exists && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return cached.report, nil
	}
	report, err := ParseRollout(path)
	if err != nil {
		return report, err
	}
	o.cache[path] = cachedRollout{size: info.Size(), modTime: info.ModTime(), report: report}
	return report, nil
}

func visibleAt(instance state.Instance, now time.Time) bool {
	if instance.Active() {
		return true
	}
	last := instance.UpdatedAt
	if instance.EndedAt != nil {
		last = *instance.EndedAt
	}
	if last.IsZero() {
		last = instance.LaunchedAt
	}
	return !last.IsZero() && !last.Before(now.Add(-Retention))
}

func uptimeAt(instance state.Instance, now time.Time) time.Duration {
	end := now
	if instance.EndedAt != nil {
		end = *instance.EndedAt
	}
	if instance.LaunchedAt.IsZero() || end.Before(instance.LaunchedAt) {
		return 0
	}
	return end.Sub(instance.LaunchedAt)
}

func chooseRoot(reports []sourceReport, sessionID string) int {
	if sessionID != "" {
		for index, source := range reports {
			if source.report.SessionID == sessionID {
				return index
			}
		}
	}
	for index, source := range reports {
		if source.report.AgentPath == "/root" {
			return index
		}
	}
	for index, source := range reports {
		if source.report.ParentThreadID == "" {
			return index
		}
	}
	return 0
}

func aggregateTokens(view *InstanceView, instance state.Instance, reports []sourceReport, rootIndex int, rolloutsComplete bool) {
	root := reports[rootIndex]
	if !root.report.Supported || !root.report.HasTokens {
		return
	}
	view.Tokens.Lifetime = root.report.Tokens
	view.Tokens.LifetimeAvailable = true

	rootBaseline, rootBaselineOK := tokenBaseline(instance, root, true)
	if !rootBaselineOK {
		view.Warnings = appendUnique(view.Warnings, "post-launch token baseline unavailable")
		return
	}
	view.Tokens.RootRun = nonnegativeDelta(root.report.Tokens, rootBaseline)
	aggregate := view.Tokens.RootRun
	allAvailable := rolloutsComplete
	currentReports := reportsInCurrentRun(instance, reports, rootIndex, rootBaseline)
	seenSessions := map[string]struct{}{reportKey(root): {}}
	for index, report := range reports {
		if index == rootIndex || !currentReports[index] {
			continue
		}
		key := reportKey(report)
		if _, exists := seenSessions[key]; exists {
			continue
		}
		seenSessions[key] = struct{}{}
		if !report.report.Supported {
			allAvailable = false
			continue
		}
		if !report.report.HasTokens {
			// A newly spawned child may not have emitted its first count yet.
			continue
		}
		baseline, ok := tokenBaseline(instance, report, false)
		if !ok {
			baseline, ok = descendantSpawnBaseline(reports, report)
		}
		if !ok {
			allAvailable = false
			continue
		}
		delta := nonnegativeDelta(report.report.Tokens, baseline)
		view.Tokens.DescendantRun += delta
		aggregate += delta
	}
	for parentIndex, parent := range reports {
		if !currentReports[parentIndex] {
			continue
		}
		for _, activity := range parent.report.Subagents {
			childIndex, exists := matchingActivityReport(reports, activity)
			explicitChildBaseline := false
			if exists {
				_, explicitChildBaseline = tokenBaseline(instance, reports[childIndex], false)
			}
			if historicalRootActivity(instance, parentIndex, rootIndex, rootBaseline, activity) && !explicitChildBaseline {
				continue
			}
			if !exists || !currentReports[childIndex] {
				allAvailable = false
			}
		}
	}
	if !allAvailable {
		view.Warnings = appendUnique(view.Warnings, "descendant token telemetry incomplete; aggregate hidden")
		return
	}
	view.Tokens.Run = aggregate
	view.Tokens.RunAvailable = true
}

func reportsInCurrentRun(instance state.Instance, reports []sourceReport, rootIndex int, rootBaseline int64) map[int]bool {
	bySession := make(map[string]int, len(reports))
	for index, source := range reports {
		if source.report.SessionID != "" {
			bySession[source.report.SessionID] = index
		}
	}
	result := make(map[int]bool, len(reports))
	visiting := make(map[int]bool, len(reports))
	var current func(int) bool
	current = func(index int) bool {
		if value, exists := result[index]; exists {
			return value
		}
		if index == rootIndex {
			result[index] = true
			return true
		}
		if visiting[index] {
			// A malformed parent cycle is kept in scope so baseline resolution
			// fails closed rather than silently dropping its usage.
			return true
		}
		visiting[index] = true
		defer delete(visiting, index)
		source := reports[index]
		if _, explicit := tokenBaseline(instance, source, false); explicit {
			result[index] = true
			return true
		}
		parentIndex, exists := bySession[source.report.ParentThreadID]
		if !exists {
			result[index] = true
			return true
		}
		if !current(parentIndex) {
			result[index] = false
			return false
		}
		if activity, found := activityForReport(reports[parentIndex], source); found &&
			historicalRootActivity(instance, parentIndex, rootIndex, rootBaseline, activity) {
			result[index] = false
			return false
		}
		result[index] = true
		return true
	}
	for index := range reports {
		current(index)
	}
	return result
}

func historicalRootActivity(instance state.Instance, parentIndex, rootIndex int, rootBaseline int64, activity SubagentActivity) bool {
	return instance.Mode == state.LaunchResume && parentIndex == rootIndex &&
		activity.HasSpawnTokens && activity.SpawnTokens <= rootBaseline
}

func activityForReport(parent sourceReport, child sourceReport) (SubagentActivity, bool) {
	if child.report.SessionID != "" {
		if activity, exists := parent.report.Subagents[child.report.SessionID]; exists {
			return activity, true
		}
	}
	for _, activity := range parent.report.Subagents {
		if activity.AgentPath != "" && activity.AgentPath == child.report.AgentPath {
			return activity, true
		}
	}
	return SubagentActivity{}, false
}

func matchingActivityReport(reports []sourceReport, activity SubagentActivity) (int, bool) {
	for index, source := range reports {
		if activity.ID != "" && source.report.SessionID == activity.ID {
			return index, true
		}
		if activity.AgentPath != "" && source.report.AgentPath == activity.AgentPath {
			return index, true
		}
	}
	return 0, false
}

func tokenBaseline(instance state.Instance, source sourceReport, root bool) (int64, bool) {
	keys := []string{
		source.report.SessionID,
		source.report.AgentPath,
		source.path,
		filepath.Base(source.path),
	}
	if root {
		keys = append(keys, "root")
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if baseline, exists := instance.TokenBaseline[key]; exists {
			return baseline, true
		}
	}
	// The supervisor stores the resumed root's token usage as the native
	// total_token_usage metric map. Descendant counters can inherit copied
	// parent history, so they require either an explicit baseline or the exact
	// parent token count captured by the matching spawn event.
	if root {
		if baseline, exists := instance.TokenBaseline["total_tokens"]; exists {
			return baseline, true
		}
	}
	if root && instance.Mode != state.LaunchResume {
		return 0, true
	}
	return 0, false
}

func descendantSpawnBaseline(reports []sourceReport, child sourceReport) (int64, bool) {
	if child.report.SessionID == "" || child.report.ParentThreadID == "" {
		return 0, false
	}
	for _, parent := range reports {
		if parent.report.SessionID != child.report.ParentThreadID {
			continue
		}
		activity, exists := parent.report.Subagents[child.report.SessionID]
		if !exists || !activity.HasSpawnTokens {
			return 0, false
		}
		return activity.SpawnTokens, true
	}
	return 0, false
}

func nonnegativeDelta(total, baseline int64) int64 {
	if total < baseline {
		return 0
	}
	return total - baseline
}

func reportKey(source sourceReport) string {
	if source.report.SessionID != "" {
		return "session:" + source.report.SessionID
	}
	return "path:" + source.path
}

func aggregateAgents(view *InstanceView, reports []sourceReport, rootIndex int) {
	type agentState struct {
		active bool
		model  string
	}
	agents := make(map[string]agentState)
	rootKey := reportKey(reports[rootIndex])
	for index, source := range reports {
		if index != rootIndex {
			key := reportKey(source)
			if key != rootKey {
				agents[key] = agentState{active: source.report.Active, model: displayOrUnavailable(source.report.Model)}
			}
		}
		for id, activity := range source.report.Subagents {
			key := "session:" + id
			if _, exists := agents[key]; exists {
				continue
			}
			agents[key] = agentState{active: activity.Active, model: Unavailable}
		}
	}
	for _, agent := range agents {
		view.Agents.Total++
		count := view.Agents.ByModel[agent.model]
		count.Total++
		if agent.active {
			view.Agents.Active++
			count.Active++
		}
		view.Agents.ByModel[agent.model] = count
	}
}

func displayOrUnavailable(value string) string {
	if strings.TrimSpace(value) == "" {
		return Unavailable
	}
	return value
}

func appendUnique(values []string, additions ...string) []string {
	seen := make(map[string]struct{}, len(values)+len(additions))
	for _, value := range values {
		seen[value] = struct{}{}
	}
	for _, value := range additions {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		values = append(values, value)
		seen[value] = struct{}{}
	}
	return values
}

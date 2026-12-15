package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"aurora/configuration"
	"aurora/internal/admin"
	"aurora/internal/core"
	"aurora/internal/failover"
	"aurora/internal/providers"
)

type refreshableService interface {
	Refresh(context.Context) error
}

type runtimeRefreshStepResult struct {
	status  string
	message string
	err     error
}

// rebuildTimeout bounds the synchronous provider rebuild (including model
// inventory refresh) performed during app.New so a hung upstream cannot
// prevent the gateway from binding its listen port.
const rebuildTimeout = 45 * time.Second

// RefreshRuntime performs a manual runtime refresh for admin-triggered actions.
// It refreshes provider/model metadata and DB-backed in-memory snapshots without
// touching exact or semantic response caches.
func (a *App) RefreshRuntime(ctx context.Context) (admin.RuntimeRefreshReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	release, err := a.acquireRuntimeRefresh(ctx)
	if err != nil {
		return admin.RuntimeRefreshReport{}, err
	}
	defer release()

	startedAt := time.Now().UTC()
	report := admin.RuntimeRefreshReport{
		Status:    admin.RuntimeRefreshStatusOK,
		StartedAt: startedAt,
		Steps:     []admin.RuntimeRefreshStep{},
	}

	registry := a.modelRegistry()
	modelListURL := a.modelListURL()

	if err := a.runRuntimeRefreshStep(&report, "providers_rebuilt", func() runtimeRefreshStepResult {
		if a.providers == nil {
			return runtimeRefreshStepResult{err: fmt.Errorf("provider runtime is unavailable")}
		}
		rawProviders := a.runtimeRawProviders()
		if len(rawProviders) == 0 {
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusSkipped,
				message: "no fresh provider config snapshot is available",
			}
		}
		count, err := a.providers.Rebuild(ctx, rawProviders, a.runtimeRawPools(), a.config, a.providers.Factory)
		if err != nil {
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusFailed,
				message: "kept previous provider runtime",
				err:     err,
			}
		}
		registerSessionHubPoolMemberships(a.sessionHub, a.providers.Pools)
		// Source-address edits must reach the rotation without a restart.
		a.syncEgress()
		registry = a.modelRegistry()
		return runtimeRefreshStepResult{message: fmt.Sprintf("rebuilt %d provider%s from current config", count, pluralSuffix(count))}
	}); err != nil {
		return report, err
	}

	if err := a.runRuntimeRefreshStep(&report, "model_list", func() runtimeRefreshStepResult {
		if registry == nil {
			return runtimeRefreshStepResult{err: fmt.Errorf("model registry is unavailable")}
		}
		if modelListURL == "" {
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusSkipped,
				message: "model metadata URL is not configured",
			}
		}
		count, err := registry.RefreshModelList(ctx, modelListURL)
		if err != nil {
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusFailed,
				message: "kept previous model metadata",
				err:     err,
			}
		}
		return runtimeRefreshStepResult{
			message: fmt.Sprintf("downloaded %d model metadata entries", count),
		}
	}); err != nil {
		return report, err
	}

	if err := a.runRuntimeRefreshStep(&report, "providers", func() runtimeRefreshStepResult {
		if registry == nil {
			return runtimeRefreshStepResult{err: fmt.Errorf("model registry is unavailable")}
		}
		err := registry.Refresh(ctx)
		issueCount := providerRefreshIssueCount(registry.ProviderRuntimeSnapshots())
		switch {
		case err != nil && registry.ModelCount() > 0:
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusPartial,
				message: "previous provider model inventory is still available",
				err:     err,
			}
		case err != nil:
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusFailed,
				message: "no provider model inventory is available",
				err:     err,
			}
		case issueCount > 0:
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusPartial,
				message: fmt.Sprintf("%d provider refresh issue%s", issueCount, pluralSuffix(issueCount)),
			}
		default:
			return runtimeRefreshStepResult{
				message: fmt.Sprintf("refreshed %d provider model%s", registry.ModelCount(), pluralSuffix(registry.ModelCount())),
			}
		}
	}); err != nil {
		return report, err
	}

	if err := a.runRuntimeRefreshStep(&report, "model_registry_cache", func() runtimeRefreshStepResult {
		if registry == nil {
			return runtimeRefreshStepResult{err: fmt.Errorf("model registry is unavailable")}
		}
		if registry.ModelCount() == 0 {
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusSkipped,
				message: "no provider models are available to persist",
			}
		}
		if err := registry.SaveToCache(ctx); err != nil {
			return runtimeRefreshStepResult{err: err}
		}
		return runtimeRefreshStepResult{message: "persisted refreshed model registry"}
	}); err != nil {
		return report, err
	}

	if err := a.runRefreshableServiceStep(&report, "auth_keys", a.authKeyService(), ctx); err != nil {
		return report, err
	}
	if err := a.runRefreshableServiceStep(&report, "aliases", a.aliasService(), ctx); err != nil {
		return report, err
	}
	if err := a.runRefreshableServiceStep(&report, "model_overrides", a.modelOverrideService(), ctx); err != nil {
		return report, err
	}
	if err := a.runRefreshableServiceStep(&report, "guardrails", a.guardrailService(), ctx); err != nil {
		return report, err
	}
	if err := a.runRefreshableServiceStep(&report, "workflows", a.workflowService(), ctx); err != nil {
		return report, err
	}

	if err := a.runRuntimeRefreshStep(&report, "fallback", func() runtimeRefreshStepResult {
		if err := a.ReloadFallback(); err != nil {
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusFailed,
				message: "fallback rules did not reload",
				err:     err,
			}
		}
		return runtimeRefreshStepResult{
			message: fmt.Sprintf("reloaded %d fallback rule%s", len(a.config.Fallback.Manual), pluralSuffix(len(a.config.Fallback.Manual))),
		}
	}); err != nil {
		return report, err
	}

	if registry != nil {
		report.ModelCount = registry.ModelCount()
		report.ProviderCount = registry.ProviderCount()
	}
	finalizeRuntimeRefreshReport(&report)

	// Refresh the admin provider inventory snapshot so dashboard edits
	// (api keys, bind IPs, models) are visible without a restart.
	if a.providers != nil && a.adminHandler != nil {
		a.adminHandler.SetConfiguredProviders(a.providers.ConfiguredProviders)
	}

	return report, nil
}

func (a *App) runRefreshableServiceStep(report *admin.RuntimeRefreshReport, name string, service refreshableService, ctx context.Context) error {
	return a.runRuntimeRefreshStep(report, name, func() runtimeRefreshStepResult {
		if service == nil {
			return runtimeRefreshStepResult{
				status:  admin.RuntimeRefreshStatusSkipped,
				message: "service is not configured",
			}
		}
		if err := service.Refresh(ctx); err != nil {
			return runtimeRefreshStepResult{err: err}
		}
		return runtimeRefreshStepResult{message: "snapshot refreshed"}
	})
}

func (a *App) runRuntimeRefreshStep(report *admin.RuntimeRefreshReport, name string, fn func() runtimeRefreshStepResult) error {
	startedAt := time.Now()
	result := fn()
	if errors.Is(result.err, context.Canceled) || errors.Is(result.err, context.DeadlineExceeded) {
		return result.err
	}

	status := strings.TrimSpace(result.status)
	if status == "" {
		if result.err != nil {
			status = admin.RuntimeRefreshStatusFailed
		} else {
			status = admin.RuntimeRefreshStatusOK
		}
	}

	step := admin.RuntimeRefreshStep{
		Name:       name,
		Status:     status,
		Message:    strings.TrimSpace(result.message),
		DurationMS: time.Since(startedAt).Milliseconds(),
	}
	if result.err != nil {
		step.Error = result.err.Error()
	}
	report.Steps = append(report.Steps, step)
	return nil
}

func finalizeRuntimeRefreshReport(report *admin.RuntimeRefreshReport) {
	report.FinishedAt = time.Now().UTC()
	report.DurationMS = report.FinishedAt.Sub(report.StartedAt).Milliseconds()
	report.Status = aggregateRuntimeRefreshStatus(report.Steps)
	if report.ModelCount == 0 && runtimeRefreshStepStatus(report.Steps, "providers") == admin.RuntimeRefreshStatusFailed {
		report.Status = admin.RuntimeRefreshStatusFailed
	}
}

func aggregateRuntimeRefreshStatus(steps []admin.RuntimeRefreshStep) string {
	hasIssue := false
	hasSuccess := false
	for _, step := range steps {
		switch step.Status {
		case admin.RuntimeRefreshStatusFailed:
			hasIssue = true
		case admin.RuntimeRefreshStatusPartial:
			hasIssue = true
			hasSuccess = true
		case admin.RuntimeRefreshStatusOK:
			hasSuccess = true
		}
	}
	switch {
	case !hasIssue:
		return admin.RuntimeRefreshStatusOK
	case hasSuccess:
		return admin.RuntimeRefreshStatusPartial
	default:
		return admin.RuntimeRefreshStatusFailed
	}
}

func runtimeRefreshStepStatus(steps []admin.RuntimeRefreshStep, name string) string {
	for _, step := range steps {
		if step.Name == name {
			return step.Status
		}
	}
	return ""
}

func providerRefreshIssueCount(snapshots []providers.ProviderRuntimeSnapshot) int {
	var count int
	for _, snapshot := range snapshots {
		if strings.TrimSpace(snapshot.LastModelFetchError) != "" || strings.TrimSpace(snapshot.LastAvailabilityError) != "" {
			count++
		}
	}
	return count
}

func pluralSuffix(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}

func (a *App) acquireRuntimeRefresh(ctx context.Context) (func(), error) {
	if a == nil {
		return nil, core.NewProviderError("runtime_refresh", http.StatusInternalServerError, "runtime refresh is unavailable", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, runtimeRefreshAcquireError(err)
	}
	ch := a.runtimeRefreshSemaphore()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, runtimeRefreshAcquireError(ctx.Err())
	}
}

func (a *App) runtimeRefreshSemaphore() chan struct{} {
	a.refreshOnce.Do(func() {
		if a.refreshCh == nil {
			a.refreshCh = make(chan struct{}, 1)
		}
	})
	return a.refreshCh
}

func runtimeRefreshAcquireError(err error) *core.GatewayError {
	if errors.Is(err, context.DeadlineExceeded) {
		return core.NewProviderError("runtime_refresh", http.StatusGatewayTimeout, "runtime refresh timed out before start", err)
	}
	return core.NewProviderError("runtime_refresh", http.StatusRequestTimeout, "runtime refresh canceled before start", err)
}

func (a *App) modelRegistry() *providers.ModelRegistry {
	if a == nil || a.providers == nil {
		return nil
	}
	return a.providers.Registry
}

// rebuildWithOverrides rebuilds the provider runtime from the base config merged
// with persisted dashboard overrides. The rebuild path synchronously refreshes
// model inventory (ReplaceProviders → Initialize); bound it so a single slow
// or self-proxying upstream cannot hang process startup forever.
func (a *App) rebuildWithOverrides(ctx context.Context) error {
	if a == nil || a.providers == nil {
		return nil
	}
	rawProviders := a.runtimeRawProviders()
	if len(rawProviders) == 0 {
		return nil
	}
	rebuildCtx, cancel := context.WithTimeout(ctx, rebuildTimeout)
	defer cancel()
	if _, err := a.providers.Rebuild(rebuildCtx, rawProviders, a.runtimeRawPools(), a.config, a.providers.Factory); err != nil {
		return err
	}
	registerSessionHubPoolMemberships(a.sessionHub, a.providers.Pools)
	// The rebuilt providers are new instances with (possibly) new bind_ips.
	// Without this the exit registry keeps the old addresses and the sidecar
	// keeps the old proxy list, so an address created or edited from the
	// dashboard is configured but never used.
	a.syncEgress()
	return nil
}

// rebuildRetryDelay bounds how soon a failed startup rebuild is retried.
// providers.Init starts its own model refresh in the background, and the
// startup rebuild loses the race to it whenever that refresh is slow, so wait
// for it to unwind before attempting the rebuild again.
const rebuildRetryDelay = 75 * time.Second

// rebuildRetryAttempts caps the background retries made for one failed
// startup rebuild.
const rebuildRetryAttempts = 3

// scheduleRebuildRetry re-applies the persisted provider/pool overrides after
// a startup rebuild that failed, so a slow or unreachable upstream cannot
// leave the gateway running with an empty model inventory until somebody
// triggers a refresh by hand. It is a no-op once models are available.
func (a *App) scheduleRebuildRetry() {
	if a == nil {
		return
	}
	go func() {
		for attempt := 1; attempt <= rebuildRetryAttempts; attempt++ {
			time.Sleep(rebuildRetryDelay)
			if registry := a.modelRegistry(); registry != nil && registry.ModelCount() > 0 {
				return
			}
			if a.adminHandler == nil {
				// app.New never finished; nothing to retry against.
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), rebuildTimeout)
			report, err := a.RefreshRuntime(ctx)
			cancel()
			if err != nil {
				slog.Warn("startup rebuild retry failed", "attempt", attempt, "error", err)
				continue
			}
			if report.ModelCount > 0 {
				slog.Info("recovered persisted provider overrides after a slow startup",
					"attempt", attempt,
					"models", report.ModelCount,
					"providers", report.ProviderCount,
				)
				return
			}
		}
		slog.Warn("persisted provider overrides are still not applied",
			"attempts", rebuildRetryAttempts)
	}()
}

// ReloadFallback re-reads the manual fallback rules from disk and swaps the
// live failover resolver so rule edits apply immediately.
func (a *App) ReloadFallback() error {
	if a == nil || a.config == nil {
		return nil
	}
	if err := config.ReloadFallbackManualRules(&a.config.Fallback); err != nil {
		return err
	}
	if a.fallbackResolver != nil {
		a.fallbackResolver.Swap(failover.NewResolver(a.config.Fallback, a.modelRegistry()))
	}
	return nil
}

func (a *App) modelListURL() string {
	if a == nil || a.config == nil {
		return ""
	}
	return strings.TrimSpace(a.config.Cache.Model.ModelList.URL)
}

// dropStartupMergedOverrides removes the names the startup merge folded into
// RawProviders from the static provider base.
//
// The merge exists so the very first providers.Init registers dashboard
// providers, but the base lives for as long as the process does. Those names
// are re-applied — and replaced wholesale — by runtimeRawProviders on every
// rebuild, so keeping them here would resurrect a provider the dashboard
// deleted until the process restarts.
func (a *App) dropStartupMergedOverrides(names []string) {
	if a == nil || len(a.rawProviders) == 0 || len(names) == 0 {
		return
	}
	for _, name := range names {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			delete(a.rawProviders, trimmed)
		}
	}
}

// keepDeclaredModelMetadata carries metadata declared in config.yaml onto the
// model list a dashboard override replaced. Overrides keep bare IDs only, so
// every declared context window / capability block would otherwise be lost on
// the next runtime refresh.
func keepDeclaredModelMetadata(base, override []config.RawProviderModel) []config.RawProviderModel {
	if len(base) == 0 {
		return override
	}
	if len(override) == 0 {
		return base
	}
	declared := make(map[string]*core.ModelMetadata, len(base))
	for _, m := range base {
		if m.Metadata != nil {
			declared[m.ID] = m.Metadata
		}
	}
	out := make([]config.RawProviderModel, 0, len(override))
	for _, m := range override {
		if m.Metadata == nil {
			if meta, ok := declared[m.ID]; ok {
				m.Metadata = meta
			}
		}
		out = append(out, m)
	}
	return out
}

func (a *App) runtimeRawProviders() map[string]config.RawProviderConfig {	if a == nil {
		return nil
	}
	out := cloneRawProviderConfigs(a.rawProviders)
	if a.providerOverrides == nil {
		return out
	}
	for name, override := range a.providerOverrides.RawConfigs() {
		// A dashboard override carries only the model IDs an operator typed.
		// Replacing the static provider wholesale dropped the metadata that
		// config.yaml declares for those same models (context_window and
		// friends), so /v1/models advertised null limits. Keep the declared
		// metadata for models the override still lists.
		if base, ok := out[name]; ok {
			override.Models = keepDeclaredModelMetadata(base.Models, override.Models)
		}
		out[name] = override
	}
	// Drop providers that were explicitly disabled via the dashboard, including
	// static providers that have a disabled override.
	for _, name := range a.providerOverrides.DisabledNames() {
		delete(out, name)
	}
	return out
}

func (a *App) runtimeRawPools() map[string]config.RawPoolConfig {
	if a == nil {
		return nil
	}
	out := cloneRawPoolConfigs(a.rawPools)
	if a.poolOverrides == nil {
		return out
	}
	return a.poolOverrides.ApplyToRawPools(out)
}

func (a *App) authKeyService() refreshableService {
	if a == nil || a.authKeys == nil || a.authKeys.Service == nil {
		return nil
	}
	return a.authKeys.Service
}

func (a *App) aliasService() refreshableService {
	if a == nil || a.aliases == nil || a.aliases.Service == nil {
		return nil
	}
	return a.aliases.Service
}

func (a *App) modelOverrideService() refreshableService {
	if a == nil || a.modelOverrides == nil || a.modelOverrides.Service == nil {
		return nil
	}
	return a.modelOverrides.Service
}

func (a *App) guardrailService() refreshableService {
	if a == nil || a.guardrails == nil || a.guardrails.Service == nil {
		return nil
	}
	return a.guardrails.Service
}

func (a *App) workflowService() refreshableService {
	if a == nil || a.workflows == nil || a.workflows.Service == nil {
		return nil
	}
	return a.workflows.Service
}

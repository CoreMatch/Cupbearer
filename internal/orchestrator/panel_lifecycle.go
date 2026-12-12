package orchestrator

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"HA-Cupbearer/internal/manifest"
)

func (o *Orchestrator) panelRetirementPath(project string) string {
	name := fmt.Sprintf("%x", sha256.Sum256([]byte(project)))
	return filepath.Join(o.store.Dir(), "retired-panel-projects", name)
}

func (o *Orchestrator) filterRetiredPanelProjects(ms []*manifest.Manifest) ([]*manifest.Manifest, []error) {
	active := make([]*manifest.Manifest, 0, len(ms))
	var errs []error
	for _, m := range ms {
		if _, err := os.Stat(o.panelRetirementPath(m.Project)); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("read retirement for %s: %w", m.Project, err))
		}
		active = append(active, m)
	}
	return active, errs
}

// SetPanelProjectEnabled removes a panel project, or enables it for the next deployment.
func (o *Orchestrator) SetPanelProjectEnabled(ctx context.Context, project string, enabled bool, panelID int) (string, error) {
	o.mutationMu.Lock()
	defer o.mutationMu.Unlock()
	o.mu.Lock()
	running := o.current != nil && o.current.State == "running"
	o.mu.Unlock()
	if running {
		return "", ErrRunInProgress
	}

	spec, configured := o.cfg.Orchestration.PanelGuard.Provision[project]
	if o.guard == nil || !configured {
		return "", fmt.Errorf("project %q is not configured for panel provisioning", project)
	}
	ms, _, errs := manifest.LoadAggregate(o.cfg.Orchestration.ScanRoots, o.cfg.Orchestration.ExternalManifests, o.importedManifestsDir())
	if len(errs) != 0 {
		return "", errors.Join(errs...)
	}
	raw := indexByProject(ms)[project]
	if raw == nil {
		return "", fmt.Errorf("project %q has no deployment manifest", project)
	}
	m := o.resolveManifest(raw)
	eff := o.effective(m)
	if m.Kind != "service" || eff.runtime != "baremetal" || eff.panelProject == "" {
		return "", fmt.Errorf("project %q is not a panel-managed Go service", project)
	}

	path := o.panelRetirementPath(project)
	if enabled {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return "enabled", nil
	}

	if panelID <= 0 {
		return "", fmt.Errorf("panel_id is required for removal")
	}
	active, readErrors := o.filterRetiredPanelProjects(ms)
	if len(readErrors) != 0 {
		return "", errors.Join(readErrors...)
	}
	for _, candidate := range active {
		if candidate.Project == project {
			continue
		}
		for _, dep := range candidate.Facts.DependsOn {
			if dep.Project == project && dep.Kind != "optional" {
				return "", fmt.Errorf("active project %q requires %q", candidate.Project, project)
			}
		}
	}
	executable := panelExePath(m, eff)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		env, err := o.guard.EnsureProject(ctx, eff.panelProject, executable, spec.Port, spec.Domains, true)
		if err != nil {
			return "", err
		}
		if id, ok := env.IntField("panel_id"); !ok || id != panelID {
			return "", fmt.Errorf("panel project ID does not match the requested removal")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return "", err
		}
		if err := file.Close(); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	// Persist retirement before contacting the panel so an interrupted deletion
	// can be retried without a concurrent CI run recreating the service.
	env, err := o.guard.RemoveProject(ctx, eff.panelProject, executable, panelID)
	if err != nil {
		return "", fmt.Errorf("project is disabled for future deploys; retry panel removal: %w", err)
	}
	action, _ := env.Data["action"].(string)
	return action, nil
}

package orchestrator

import (
	"fmt"
	"os"
	"slices"
	"sort"

	"HA-Cupbearer/internal/distribution/store"
	"HA-Cupbearer/internal/manifest"
)

// ActionCapabilities describes which operations this deployment context can
// perform. Preflight still checks the selected scope and live prerequisites.
type ActionCapabilities struct {
	CanDeploy   bool `json:"can_deploy"`
	CanRollback bool `json:"can_rollback"`
}

func (eff effective) managed() bool {
	return eff.runtime == "container" || eff.manager == "tinyvisor" || eff.panelProject != ""
}

func (o *Orchestrator) DeploymentOptions(raw *manifest.Manifest) (ActionCapabilities, []string) {
	m := o.resolveManifest(raw)
	eff := o.effective(m)
	managed := m.Kind == "service" && eff.managed()
	capabilities := ActionCapabilities{CanDeploy: managed, CanRollback: managed}
	if !managed || eff.runtime != "baremetal" || m.Baremetal.Artifact.Source != "local_path" {
		return capabilities, nil
	}

	var versions []string
	for version := range m.Baremetal.Artifact.LocalVersions {
		if version == m.ServiceVersion {
			continue
		}
		selected := *m
		applyTarget(&selected, version)
		path := selected.ResolveLocalPath()
		bin, binErr := os.Stat(path)
		sum, sumErr := os.Stat(path + ".sha256")
		if binErr == nil && sumErr == nil && bin.Mode().IsRegular() && sum.Mode().IsRegular() {
			versions = append(versions, version)
		}
	}
	sort.Strings(versions)
	return capabilities, versions
}

func (o *Orchestrator) validateTargets(ms []*manifest.Manifest, order []string, targets map[string]string) error {
	if len(targets) == 0 {
		return nil
	}
	byProject := indexByProject(ms)
	for project, version := range targets {
		if !slices.Contains(order, project) {
			return fmt.Errorf("target version supplied for project %q outside deployment scope", project)
		}
		m := o.resolveManifest(byProject[project])
		eff := o.effective(m)
		if m.Kind == "service" && eff.managed() && eff.runtime == "baremetal" {
			artifact := m.Baremetal.Artifact
			switch artifact.Source {
			case "grail":
				if version != "latest" && len(version) <= 128 && store.VersionRe.MatchString(version) {
					continue
				}
			case "local_path":
				if version != m.ServiceVersion && artifact.LocalVersions[version] != "" {
					continue
				}
			}
		}
		return fmt.Errorf("version %q is not a registered deployment target for project %q", version, project)
	}
	return nil
}

// applyTarget is called on a resolved copy after validateTargets accepts the selection.
func applyTarget(m *manifest.Manifest, version string) {
	if version == "" {
		return
	}
	if m.Baremetal.Artifact.Source == "grail" {
		m.Baremetal.Artifact.Grail.Version = version
		return
	}
	m.Baremetal.Artifact.LocalPath = m.Baremetal.Artifact.LocalVersions[version]
	m.ServiceVersion = version
}

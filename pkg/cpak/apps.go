/*
 * Copyright (c) 2025 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package cpak

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/mirkobrombin/cpak/pkg/integrity"
	"github.com/mirkobrombin/cpak/pkg/logger"
	"github.com/mirkobrombin/cpak/pkg/types"
)

// GetInstalledApps returns a list of installed applications.
//
// Note: this function should always be called after the Audit function
// to ensure that the store is in a consistent state.
func (c *Cpak) GetInstalledApps() (apps []types.Application, err error) {
	store, err := NewStore(c.Options.StorePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open store for GetInstalledApps: %w", err)
	}
	defer store.Close()

	apps, err = store.GetApplications()
	if err != nil {
		return nil, fmt.Errorf("failed to get applications from store: %w", err)
	}
	return
}

// getStoredApplication returns the stored application matching the given
// criteria, if any.
func (c *Cpak) getStoredApplication(origin, version, branch, commit, release string) (app types.Application, err error) {
	store, err := NewStore(c.Options.StorePath)
	if err != nil {
		return app, err
	}
	defer store.Close()

	return store.GetApplicationByOrigin(origin, version, branch, commit, release)
}

// storeApplication saves the given application in the store.
func (c *Cpak) storeApplication(app types.Application) (err error) {
	store, err := NewStore(c.Options.StorePath)
	if err != nil {
		return err
	}
	defer store.Close()

	return store.NewApplication(app)
}

// updateDeps groups the operations an update performs outside of the store,
// so that tests can replace them.
type updateDeps struct {
	latestRelease  func(origin string) (string, error)
	fetchManifest  func(origin, branch, release, commit string) (*types.CpakManifest, error)
	installDeps    func(origin string, manifest *types.CpakManifest) ([]types.Dependency, error)
	pull           func(image, cpakImageId, origin string) ([]string, string, string, error)
	buildRuntime   func(layers []string, sources []types.RuntimeSource) ([]string, error)
	buildLocale    func(layers []string, image, config string, override types.Override) ([]string, error)
	prepareStorage func(app types.Application) error
	stop           func(app types.Application) error
	createExports  func(app types.Application) error
	removeExports  func(old types.Application, updated types.Application) error
}

// UpdateOptions controls updates which need explicit permission approval.
type UpdateOptions struct {
	ConfirmPermissions func([]types.UpdateResult) bool
}

func (c *Cpak) newUpdateDeps() updateDeps {
	return updateDeps{
		latestRelease:  c.GetLatestRelease,
		fetchManifest:  c.FetchManifest,
		installDeps:    c.installDependencies,
		pull:           c.pull,
		buildRuntime:   c.BuildRuntimeLayers,
		buildLocale:    c.BuildLocaleLayer,
		prepareStorage: c.PrepareApplicationStorage,
		stop:           c.stopApplicationContainers,
		createExports:  c.createExports,
		removeExports:  c.removeStaleExports,
	}
}

// Update updates the installed application matching the given origin, or every
// installed application when the origin is empty. Each application is updated
// according to how it was installed and its outcome is returned as a structured
// result, so that the caller can format it.
func (c *Cpak) Update(origin string) (results []types.UpdateResult, err error) {
	return c.updateWithOptions(origin, c.newUpdateDeps(), UpdateOptions{})
}

func (c *Cpak) update(origin string, deps updateDeps) (results []types.UpdateResult, err error) {
	return c.updateWithOptions(origin, deps, UpdateOptions{})
}

// UpdateWithOptions updates applications after checking requested permissions.
func (c *Cpak) UpdateWithOptions(origin string, options UpdateOptions) (results []types.UpdateResult, err error) {
	return c.updateWithOptions(origin, c.newUpdateDeps(), options)
}

func (c *Cpak) updateWithOptions(origin string, deps updateDeps, options UpdateOptions) (results []types.UpdateResult, err error) {
	// An interrupted update is finished here, where an update is what the
	// caller asked for, instead of on every invocation of every command.
	if err = c.RecoverUpdateTransactions(); err != nil {
		return nil, err
	}
	apps, err := c.GetInstalledApps()
	if err != nil {
		return nil, err
	}

	origin = strings.ToLower(origin)
	selected := []types.Application{}
	for _, app := range apps {
		if origin != "" && strings.ToLower(app.Origin) != origin {
			continue
		}
		selected = append(selected, app)
	}

	if origin != "" && len(selected) == 0 {
		return nil, fmt.Errorf("application not installed: %s", origin)
	}

	preflight := make([]types.UpdateResult, 0, len(selected))
	approvalNeeded := []types.UpdateResult{}
	for _, app := range selected {
		var result types.UpdateResult
		if app.Flatpak != nil {
			result, _ = c.preflightFlatpakUpdate(app)
		} else {
			result = c.preflightUpdate(app, deps)
		}
		preflight = append(preflight, result)
		if len(result.PermissionAdditions) > 0 {
			approvalNeeded = append(approvalNeeded, result)
		}
	}

	approved := len(approvalNeeded) == 0 || options.ConfirmPermissions != nil && options.ConfirmPermissions(approvalNeeded)
	approvedAdditions := map[string]map[string]bool{}
	if approved {
		for _, result := range approvalNeeded {
			approvedAdditions[result.Origin] = map[string]bool{}
			for _, addition := range result.PermissionAdditions {
				approvedAdditions[result.Origin][addition] = true
			}
		}
	}
	results = make([]types.UpdateResult, 0, len(preflight))
	for index, app := range selected {
		result := preflight[index]
		if result.Status != "" {
			if result.Status == types.UpdateStatusUpToDate {
				if deps.prepareStorage != nil {
					if err := deps.prepareStorage(app); err != nil {
						result = failedUpdate(result, err)
					}
				}
				if err := deps.createExports(app); err != nil {
					result = failedUpdate(result, err)
				}
			}
			results = append(results, result)
			continue
		}
		if len(result.PermissionAdditions) > 0 && !approved {
			result.Status = types.UpdateStatusPermissionDenied
			result.Reason = "additional permissions were not approved"
			results = append(results, result)
			continue
		}
		if app.Flatpak != nil {
			results = append(results, c.updateFlatpakApplication(app, deps, approvedAdditions[app.Origin]))
			continue
		}
		results = append(results, c.updateApplication(app, deps, approvedAdditions[app.Origin]))
	}

	return results, nil
}

func (c *Cpak) preflightUpdate(app types.Application, deps updateDeps) (result types.UpdateResult) {
	result = types.UpdateResult{
		Origin:     app.Origin,
		Name:       app.Name,
		SourceType: app.SourceType(),
		OldVersion: app.Version,
		NewVersion: app.Version,
	}
	if app.Commit != "" {
		result.Status = types.UpdateStatusPinned
		result.Reason = "installed from an immutable commit"
		return result
	}

	branch := app.Branch
	release := app.Release
	switch result.SourceType {
	case "branch":
	case "release":
		latest, err := deps.latestRelease(app.Origin)
		if err != nil {
			if errors.Is(err, ErrLatestReleaseUnsupported) {
				result.Status = types.UpdateStatusUnsupported
				result.Reason = err.Error()
				return result
			}
			return failedUpdate(result, err)
		}
		// Refresh existing OCI releases once even if the package version
		// is unchanged, so their layers move to the verified cache.
		if latest == app.Release && !usesLegacyOCILayers(app) {
			result.Status = types.UpdateStatusUpToDate
			return result
		}
		release = latest
		result.NewVersion = latest
	default:
		result.Status = types.UpdateStatusUnsupported
		result.Reason = "unknown source type"
		return result
	}

	manifest, err := deps.fetchManifest(app.Origin, branch, release, "")
	if err != nil {
		return failedUpdate(result, err)
	}
	if err = c.ValidateManifest(manifest); err != nil {
		return failedUpdate(result, err)
	}
	override, err := installedOverride(manifest)
	if err != nil {
		return failedUpdate(result, err)
	}
	stored := installedRecordOverride(app)
	result.PermissionChanges = stored.Diff(override)
	result.PermissionAdditions = stored.Additions(override)
	sessionChanges, sessionAdditions := sessionPermissionChanges(app.ParsedSessions, manifest.Sessions)
	result.PermissionChanges = append(result.PermissionChanges, sessionChanges...)
	result.PermissionAdditions = append(result.PermissionAdditions, sessionAdditions...)
	return result
}

func usesLegacyOCILayers(app types.Application) bool {
	return app.Image != "" && usesLegacyLayers(app)
}

func usesLegacyLayers(app types.Application) bool {
	for _, layer := range app.ParsedLayers {
		if !strings.HasPrefix(layer, integrity.VerifiedOCILayerPrefix) && !strings.HasPrefix(layer, integrity.LocalLayerPrefix) {
			return true
		}
	}
	return false
}

// updateApplication updates a single installed application, restoring the
// previous store record and exports whenever a step fails.
func (c *Cpak) updateApplication(app types.Application, deps updateDeps, approvedAdditions map[string]bool) (result types.UpdateResult) {
	result = types.UpdateResult{
		Origin:     app.Origin,
		Name:       app.Name,
		SourceType: app.SourceType(),
		OldVersion: app.Version,
		NewVersion: app.Version,
	}

	// moving an application bound to a commit would mean picking a version
	// the user never asked for
	if app.Commit != "" {
		result.Status = types.UpdateStatusPinned
		result.Reason = "installed from an immutable commit"
		return result
	}

	branch := app.Branch
	release := app.Release

	switch result.SourceType {
	case "branch":
	case "release":
		latest, errLatest := deps.latestRelease(app.Origin)
		if errLatest != nil {
			if errors.Is(errLatest, ErrLatestReleaseUnsupported) {
				result.Status = types.UpdateStatusUnsupported
				result.Reason = errLatest.Error()
				return result
			}
			return failedUpdate(result, errLatest)
		}
		release = latest
	default:
		result.Status = types.UpdateStatusUnsupported
		result.Reason = "unknown source type"
		return result
	}

	manifest, err := deps.fetchManifest(app.Origin, branch, release, "")
	if err != nil {
		return failedUpdate(result, err)
	}

	if err = c.ValidateManifest(manifest); err != nil {
		return failedUpdate(result, err)
	}
	override, err := installedOverride(manifest)
	if err != nil {
		return failedUpdate(result, err)
	}
	if err = c.refuseCpakStateGrants(override, manifest.Sessions); err != nil {
		return failedUpdate(result, err)
	}
	stored := installedRecordOverride(app)
	result.PermissionChanges = stored.Diff(override)
	result.PermissionAdditions = stored.Additions(override)
	sessionChanges, sessionAdditions := sessionPermissionChanges(app.ParsedSessions, manifest.Sessions)
	result.PermissionChanges = append(result.PermissionChanges, sessionChanges...)
	result.PermissionAdditions = append(result.PermissionAdditions, sessionAdditions...)
	for _, addition := range result.PermissionAdditions {
		if !approvedAdditions[addition] {
			result.Status = types.UpdateStatusPermissionDenied
			result.Reason = "additional permissions were not approved"
			return result
		}
	}

	dependencies, err := deps.installDeps(app.Origin, manifest)
	if err != nil {
		return failedUpdate(result, err)
	}

	version := branch
	if release != "" {
		version = release
	}
	imageIdBase := manifest.Name + ":" + result.SourceType + ":" + version + ":" + app.Origin
	cpakImageId := base64.StdEncoding.EncodeToString([]byte(imageIdBase))
	image, err := resolveManifestImage(manifest, branch, release, "")
	if err != nil {
		return failedUpdate(result, err)
	}

	layers, config, imageDigest, err := deps.pull(image, cpakImageId, app.Origin)
	if err != nil {
		return failedUpdate(result, err)
	}
	pulled := layers
	layers, err = deps.buildRuntime(layers, manifest.RuntimeSources)
	if err != nil {
		return failedUpdate(result, err)
	}
	layers, err = deps.buildLocale(layers, manifest.Image, config, manifest.Override)
	if err != nil {
		return failedUpdate(result, err)
	}
	// A layer cpak built is never downloaded under the digest it is stored as,
	// so no pull will ever bind it and an update that skipped this would leave
	// the application impossible to describe and therefore to enrol.
	if err = c.bindBuiltLayers(pulled, layers); err != nil {
		return failedUpdate(result, err)
	}

	updated := types.Application{
		CpakId:               cpakImageId,
		Name:                 manifest.Name,
		Version:              version,
		Origin:               app.Origin,
		Branch:               branch,
		Release:              release,
		CreatedAt:            app.CreatedAt,
		UpdatedAt:            time.Now(),
		InstallTimestamp:     time.Now(),
		ParsedBinaries:       manifest.Binaries,
		ParsedServices:       manifest.Services,
		ParsedDesktopEntries: manifest.DesktopEntries,
		ParsedSessions:       manifest.Sessions,
		ParsedDependencies:   dependencies,
		ParsedAddons:         manifest.Addons,
		ParsedAddonProvider:  manifest.AddonProvider,
		IdleTime:             manifest.IdleTime,
		ParsedLayers:         layers,
		RuntimeSources:       manifest.RuntimeSources,
		Config:               config,
		Image:                image,
		ImageDigest:          imageDigest,
		ParsedOverride:       override,
		// An update refreshes what a package is, never who asked for it, so
		// how the installation came to be here travels with it. Losing it
		// would hand an origin its launchers back and widen it on its next
		// launch, both of which the user never asked for.
		PulledIn:   app.PulledIn,
		PulledInBy: app.PulledInBy,
	}
	if deps.prepareStorage != nil {
		if err = deps.prepareStorage(updated); err != nil {
			return failedUpdate(result, err)
		}
	}
	if sameInstallation(app, updated) {
		if err = deps.createExports(updated); err != nil {
			return failedUpdate(result, err)
		}
		if app.ImageDigest == "" {
			if err = c.replaceApplication(app, updated); err != nil {
				return failedUpdate(result, err)
			}
		}
		// An installation that changed nothing still has to be enrolled: it is
		// how an application installed before enrolment existed gets an anchor
		// without being reinstalled. An anchor the ledger already holds costs
		// nothing here, and the manifest travels with it because an update is
		// the other moment cpak holds one: a package the publisher signed since
		// it was installed is recognised without waiting for it to change.
		c.EnrolPublishedApplication(updated, PublishedPackage{Manifest: manifest})
		result.Status = types.UpdateStatusUpToDate
		return result
	}

	transaction, err := c.beginUpdateTransaction(app, updated)
	if err != nil {
		return failedUpdate(result, err)
	}

	// the new installation is complete, the old one can be replaced
	if err = deps.createExports(updated); err != nil {
		restoreExports(app, updated, deps)
		return failedUpdate(result, err)
	}

	if err = deps.stop(app); err != nil {
		restoreExports(app, updated, deps)
		return failedUpdate(result, err)
	}
	if err = c.recordRollbackHistory(app); err != nil {
		restoreExports(app, updated, deps)
		return failedUpdate(result, err)
	}

	if err = c.replaceApplication(app, updated); err != nil {
		restoreExports(app, updated, deps)
		return failedUpdate(result, err)
	}
	if err = c.commitUpdateTransaction(transaction); err != nil {
		return failedUpdate(result, err)
	}

	if err = deps.removeExports(app, updated); err != nil {
		logger.Printf("Warning: could not remove the stale exports of %s: %v", app.Name, err)
	}
	if err = c.finishUpdateTransaction(transaction); err != nil {
		return failedUpdate(result, err)
	}
	// The update stands: what the application is has changed, so the anchor
	// that names it has to change with it or the next launch is refused. The
	// manifest the update applied goes with it, because the state a publisher
	// signed is that manifest and the image it resolved to, and this is the
	// last moment either of them is in hand.
	c.EnrolPublishedApplication(updated, PublishedPackage{Manifest: manifest})

	result.Status = types.UpdateStatusUpdated
	result.NewVersion = updated.Version
	return result
}

func sessionPermissionChanges(current, updated []types.Session) (changes, additions []string) {
	previous := make(map[string]types.Session, len(current))
	for _, session := range current {
		previous[session.ID] = session
	}
	for _, session := range updated {
		old, found := previous[session.ID]
		if !found {
			changes = append(changes, "session:"+session.ID)
			additions = append(additions, "session:"+session.ID)
			continue
		}
		for _, permission := range old.Override.Diff(session.Override) {
			changes = append(changes, "session:"+session.ID+":"+permission)
		}
		for _, permission := range old.Override.Additions(session.Override) {
			additions = append(additions, "session:"+session.ID+":"+permission)
		}
		delete(previous, session.ID)
	}
	for id := range previous {
		changes = append(changes, "session:"+id)
	}
	return changes, additions
}

// restoreExports rolls the exports back to the application which was not
// replaced after all.
func restoreExports(app types.Application, updated types.Application, deps updateDeps) {
	if err := deps.removeExports(updated, app); err != nil {
		logger.Printf("Warning: could not remove the exports of the aborted update of %s: %v", app.Name, err)
	}
	if err := deps.createExports(app); err != nil {
		logger.Printf("Warning: could not restore the exports of %s: %v", app.Name, err)
	}
}

// replaceApplication stores the updated application in place of the one it
// replaces. The old record is dropped first and restored on failure, so that
// the store never holds both.
func (c *Cpak) replaceApplication(app types.Application, updated types.Application) (err error) {
	store, err := NewStore(c.Options.StorePath)
	if err != nil {
		return err
	}
	defer store.Close()

	if app.CpakId == updated.CpakId {
		return store.NewApplication(updated)
	}

	if err = store.RemoveApplicationByCpakId(app.CpakId); err != nil {
		return err
	}

	if err = store.NewApplication(updated); err != nil {
		if restoreErr := store.NewApplication(app); restoreErr != nil {
			return fmt.Errorf("failed to store %s and to restore %s: %w", updated.CpakId, app.CpakId, restoreErr)
		}
		return err
	}

	return nil
}

// stopApplicationContainers stops and cleans up every container of the given
// application.
//
// Note: the store is closed before the cleanup, since it cannot be opened
// twice at the same time.
func (c *Cpak) stopApplicationContainers(app types.Application) (err error) {
	store, err := NewStore(c.Options.StorePath)
	if err != nil {
		return err
	}

	if app.CpakId == "" {
		_ = store.Close()
		return errors.New("application CpakId is required to stop its containers")
	}
	containers, err := store.GetContainers()
	closeErr := store.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}

	owner := map[string]types.Application{app.CpakId: app}
	for _, container := range containers {
		if _, owned := applicationForContainer(owner, container); !owned {
			continue
		}
		terminateContainerProcess(container)
		if cleanupErr := c.CleanupContainer(container); cleanupErr != nil {
			logger.Printf("Warning: error during container cleanup %s: %v", container.CpakId, cleanupErr)
		}
	}

	return nil
}

// sameInstallation reports whether the resolved application is the one already
// installed, meaning there is nothing to replace.
func sameInstallation(app types.Application, updated types.Application) bool {
	if app.CpakId != updated.CpakId || app.Version != updated.Version || app.Config != updated.Config {
		return false
	}
	if app.Image != "" && app.Image != updated.Image {
		return false
	}
	if app.ImageDigest != "" && app.ImageDigest != updated.ImageDigest {
		return false
	}
	if !reflect.DeepEqual(app.ParsedLayers, updated.ParsedLayers) {
		return false
	}
	if !reflect.DeepEqual(app.ParsedBinaries, updated.ParsedBinaries) {
		return false
	}
	if !reflect.DeepEqual(app.ParsedServices, updated.ParsedServices) {
		return false
	}
	if !reflect.DeepEqual(app.ParsedDesktopEntries, updated.ParsedDesktopEntries) {
		return false
	}
	if !reflect.DeepEqual(app.ParsedSessions, updated.ParsedSessions) {
		return false
	}
	if !reflect.DeepEqual(app.ParsedAddons, updated.ParsedAddons) {
		return false
	}
	if !reflect.DeepEqual(app.ParsedAddonProvider, updated.ParsedAddonProvider) {
		return false
	}
	if app.IdleTime != updated.IdleTime {
		return false
	}
	if !reflect.DeepEqual(app.ParsedDependencies, updated.ParsedDependencies) {
		return false
	}
	if !reflect.DeepEqual(app.RuntimeSources, updated.RuntimeSources) {
		return false
	}
	return sameOverride(app.ParsedOverride, updated.ParsedOverride)
}

// sameOverride compares overrides the way the store keeps them, so an empty
// list read back as nil is not taken for a change of permissions.
func sameOverride(stored, updated types.Override) bool {
	first, err := json.Marshal(stored)
	if err != nil {
		return false
	}
	second, err := json.Marshal(updated)
	if err != nil {
		return false
	}
	return string(first) == string(second)
}

func failedUpdate(result types.UpdateResult, err error) types.UpdateResult {
	result.Status = types.UpdateStatusFailed
	result.Reason = err.Error()
	result.Err = err
	return result
}

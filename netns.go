package main

// Containers that share another container's network namespace
// (`network_mode: service:gluetun`, `--network container:vpn`) stay attached
// to the namespace of the container they were started with. When Mr-DNA
// replaces that container, they're left with only loopback until they are
// recreated too. So every swap notes them first and recreates them onto the
// new container afterwards, after a rollback as well.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
)

// netDep is a container sharing the namespace of owner (by container name,
// which survives the swap: compose and recreate both keep it).
type netDep struct {
	c     ContainerSummary
	owner string // name of the container whose namespace it uses
}

// appliedWarning: the update itself is in and healthy, but something next to
// it needs a hand. Recorded as applied, with the warning as its detail.
type appliedWarning struct{ msg string }

func (w *appliedWarning) Error() string { return w.msg }

// netDependents finds running containers using the network namespace of any
// of owners (container IDs), except those in skip (they move anyway).
func (a *App) netDependents(ctx context.Context, owners []string, skip map[string]bool) []netDep {
	if len(owners) == 0 {
		return nil
	}
	names := map[string]string{} // owner id -> name
	for _, id := range owners {
		if c, err := a.docker.InspectContainer(ctx, id); err == nil {
			names[c.ID] = short(c.Name)
		}
	}
	list, err := a.docker.ListContainers(ctx, false)
	if err != nil {
		return nil
	}
	var deps []netDep
	for _, c := range list {
		if skip[c.ID] {
			continue
		}
		target, ok := strings.CutPrefix(c.HostConfig.NetworkMode, "container:")
		if !ok || target == "" {
			continue
		}
		for id, name := range names {
			if strings.HasPrefix(id, target) || target == name {
				deps = append(deps, netDep{c: c, owner: name})
				break
			}
		}
	}
	return deps
}

// relink recreates deps onto the current container of their owner.
func (a *App) relink(ctx context.Context, deps []netDep) error {
	if len(deps) == 0 {
		return nil
	}
	type group struct {
		ci       *ComposeInfo
		services []string
	}
	groups := map[string]*group{}
	var errs []string
	for _, d := range deps {
		lb := d.c.Labels
		if p, s := lb["com.docker.compose.project"], lb["com.docker.compose.service"]; p != "" && s != "" {
			g := groups[p]
			if g == nil {
				g = &group{ci: &ComposeInfo{Project: p, Service: s, WorkingDir: lb["com.docker.compose.project.working_dir"],
					ConfigFiles: splitList(lb["com.docker.compose.project.config_files"]),
					EnvFiles:    splitList(lb["com.docker.compose.project.environment_file"])}}
				groups[p] = g
			}
			if !contains(g.services, s) {
				g.services = append(g.services, s)
			}
			continue
		}
		if err := a.recreateOnto(ctx, d); err != nil {
			errs = append(errs, err.Error())
		}
	}
	projects := make([]string, 0, len(groups))
	for p := range groups {
		projects = append(projects, p)
	}
	sort.Strings(projects)
	for _, p := range projects {
		g := groups[p]
		sort.Strings(g.services)
		// compose resolves service:/container: to the owner's current container.
		if _, err := a.compose(ctx, g.ci, append([]string{"up", "-d", "--no-deps", "--force-recreate", "--pull", "never"}, g.services...)...); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		ids, err := a.serviceContainers(ctx, p, g.services)
		if err == nil {
			_, err = a.waitAll(ctx, ids)
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", strings.Join(g.services, ", "), err))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// relinkNote is the hint shown when relink failed.
func relinkNote(deps []netDep, err error) string {
	var names []string
	for _, d := range deps {
		if len(d.c.Names) > 0 {
			names = append(names, short(d.c.Names[0]))
		}
	}
	return fmt.Sprintf("containers sharing its network (%s) couldn't be restarted onto it, so they may have no network: %v. Recreate them (a restart isn't enough): `docker compose up -d --force-recreate <service>`",
		strings.Join(names, ", "), err)
}

// recreateOnto recreates a plain (non-compose) container with its network
// namespace pointed at the owner's current container.
func (a *App) recreateOnto(ctx context.Context, d netDep) error {
	owner, err := a.docker.InspectContainer(ctx, d.owner)
	if err != nil {
		return fmt.Errorf("%s: find %s: %w", d.c.ID[:12], d.owner, err)
	}
	old, err := a.docker.InspectContainer(ctx, d.c.ID)
	if err != nil {
		return err
	}
	name := short(old.Name)
	oldImg, err := a.docker.InspectImage(ctx, old.Image)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	body, err := recreateBody(old, oldImg, old.Config.Image)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	hc, _ := body["HostConfig"].(map[string]any)
	if hc == nil {
		return fmt.Errorf("%s: no HostConfig", name)
	}
	hc["NetworkMode"] = "container:" + owner.ID
	parked := name + "-mrdna-old"
	if err := a.docker.StopContainer(ctx, old.ID); err != nil {
		return fmt.Errorf("%s: stop: %w", name, err)
	}
	if err := a.docker.RenameContainer(ctx, old.ID, parked); err != nil {
		_ = a.docker.StartContainer(ctx, old.ID)
		return fmt.Errorf("%s: rename: %w", name, err)
	}
	newID, err := a.docker.CreateContainer(ctx, name, body)
	if err == nil {
		err = a.docker.StartContainer(ctx, newID)
	}
	if err == nil {
		err = a.docker.WaitHealthy(ctx, newID, a.cfg.HealthTimeout, a.cfg.StableFor)
	}
	if err != nil {
		if newID != "" {
			_ = a.docker.RemoveContainer(ctx, newID, true)
		}
		_ = a.docker.RenameContainer(ctx, old.ID, name)
		_ = a.docker.StartContainer(ctx, old.ID)
		return fmt.Errorf("%s: %w", name, err)
	}
	_ = a.docker.RemoveContainer(ctx, old.ID, false)
	log.Printf("%s: recreated onto %s's new network namespace", name, d.owner)
	return nil
}

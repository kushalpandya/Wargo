// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kushalpandya/wargo/internal/docker"
	"github.com/kushalpandya/wargo/internal/host"
	"github.com/kushalpandya/wargo/internal/procs"
	"github.com/kushalpandya/wargo/internal/server"
)

func init() {
	server.RegisterFeature(func(d *server.Deps) (server.Registrar, error) {
		dc := docker.Shared(d.Cfg.Docker.Socket)
		resolve := func(ctx context.Context, id string) string {
			name, _ := dc.ContainerName(ctx, id)
			return name
		}
		s := procs.New(d.Hub, d.Audit, d.Elevate, resolve)
		// Warden restarts the container a runaway process or a zombie
		// build-up belongs to, never Wargo's own.
		self := host.SelfContainerID()
		s.UseWarden(d.Warden, func(ctx context.Context, id string) error {
			if self != "" && (strings.HasPrefix(self, id) || strings.HasPrefix(id, self)) {
				return errors.New("refusing to restart Wargo's own container")
			}
			ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			return dc.Restart(ctx, id)
		})
		return s, nil
	})
}

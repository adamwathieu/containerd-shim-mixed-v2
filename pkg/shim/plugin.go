//go:build linux

package shim

import (
	"flag"

	"github.com/awathieu/containerd-shim-mixed-v2/pkg/config"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
)

func init() {
	registry.Register(&plugin.Registration{
		Type: plugins.TTRPCPlugin,
		ID:   "task",
		Requires: []plugin.Type{
			plugins.InternalPlugin,
		},
		InitFn: func(ic *plugin.InitContext) (interface{}, error) {
			sd, err := ic.GetByID(plugins.InternalPlugin, "shutdown")
			if err != nil {
				return nil, err
			}
			addr := ""
			if f := flag.Lookup("address"); f != nil {
				addr = f.Value.String()
			}
			pubBin := ""
			if f := flag.Lookup("publish-binary"); f != nil {
				pubBin = f.Value.String()
			}
			if pubBin == "" {
				pubBin = config.ResolveContainerdBinary()
			}
			return NewService(ic.Context, addr, pubBin, sd.(shutdown.Service))
		},
	})
}

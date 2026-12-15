//go:build linux

package main

import (
	"context"

	mixedshim "github.com/awathieu/containerd-shim-mixed-v2/pkg/shim"
	"github.com/containerd/containerd/v2/pkg/shim"
)

func main() {
	shim.Run(context.Background(), mixedshim.NewManager("io.containerd.mixed.v2"))
}

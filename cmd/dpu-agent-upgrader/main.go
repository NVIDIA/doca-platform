//go:build linux

/*
Copyright 2026 NVIDIA

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/upgrader"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := upgrader.Run(ctx, os.Args[1:]); err != nil {
		// Kubelet falls back to stderr if the termination log isn't writable.
		_ = os.WriteFile("/dev/termination-log", []byte(err.Error()), 0o644)
		fmt.Fprintf(os.Stderr, "dpu-agent upgrade failed: %v\n", err)
		os.Exit(1)
	}
}

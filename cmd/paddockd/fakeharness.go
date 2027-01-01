// SPDX-License-Identifier: AGPL-3.0-only

//go:build fakeharness

package main

import "github.com/wenfengwang/paddock/internal/daemon/fakeadapter"

func init() { openHarness = fakeadapter.Scripted }

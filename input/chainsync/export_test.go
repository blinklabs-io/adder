// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

// Share the scripted ChainSync peers with the external Kafka replay test
// without importing the Kafka input from the package it depends on.
var (
	ExerciseRecorder     = exerciseRecorder
	CreateRecordingTopic = createRecordingTopic
)

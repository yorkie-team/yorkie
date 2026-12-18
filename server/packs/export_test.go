/*
 * Copyright 2026 The Yorkie Authors. All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package packs

import (
	"context"

	"github.com/yorkie-team/yorkie/api/types"
)

// StoreSnapshot exposes storeSnapshot to the external tests.
var StoreSnapshot = storeSnapshot

// SetAfterSnapshotPull sets the hook pullSnapshot runs between building its
// answer and caching it, and returns a function that clears it.
func SetAfterSnapshotPull(hook func(ctx context.Context, refKey types.DocRefKey)) func() {
	afterSnapshotPull = hook
	return func() { afterSnapshotPull = nil }
}

// SetAfterSnapshotBuild sets the hook pullSnapshot runs right after the build
// has cached its document, and returns a function that clears it.
func SetAfterSnapshotBuild(hook func(ctx context.Context, refKey types.DocRefKey)) func() {
	afterSnapshotBuild = hook
	return func() { afterSnapshotBuild = nil }
}

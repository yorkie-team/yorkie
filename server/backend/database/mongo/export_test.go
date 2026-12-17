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

package mongo

import (
	gotime "time"

	"github.com/yorkie-team/yorkie/api/types"
)

// SetAfterDocRead sets the hook FindDocInfoByRefKey runs between the MongoDB
// read of a cache miss and the cache fill. Set it before the client is used
// concurrently.
func (c *Client) SetAfterDocRead(hook func(refKey types.DocRefKey)) {
	c.afterDocRead = hook
}

// SetAbandonedChangeAge sets how old a change past the stored server seq must
// be before a push reclaims it. Set it before the client is used concurrently.
func (c *Client) SetAbandonedChangeAge(age gotime.Duration) {
	c.abandonedChangeAge = age
}

// SetAfterChangesInserted sets the hook CreateChangeInfos runs between the
// insert of the changes and the update of the server seq. Set it before the
// client is used concurrently.
func (c *Client) SetAfterChangesInserted(hook func(refKey types.DocRefKey)) {
	c.afterChangesInserted = hook
}

// SetAfterAbandonedDeleted sets the hook a push runs once it deleted
// abandoned changes, before it retries its insert. Set it before the client
// is used concurrently.
func (c *Client) SetAfterAbandonedDeleted(hook func(refKey types.DocRefKey)) {
	c.afterAbandonedDeleted = hook
}

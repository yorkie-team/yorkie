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

package memory

import (
	"fmt"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/server/backend/database"
)

// ClearWebhookSigningKey empties the stored webhook signing key of the
// project, as on a project created before the field existed.
func (d *DB) ClearWebhookSigningKey(id types.ID) error {
	txn := d.db.Txn(true)
	defer txn.Abort()

	raw, err := txn.First(tblProjects, "id", id.String())
	if err != nil {
		return fmt.Errorf("clear webhook signing key of %s: %w", id, err)
	}
	if raw == nil {
		return fmt.Errorf("%s: %w", id, database.ErrProjectNotFound)
	}

	info := raw.(*database.ProjectInfo).DeepCopy()
	info.WebhookSigningKey = ""
	if err := txn.Insert(tblProjects, info); err != nil {
		return fmt.Errorf("clear webhook signing key of %s: %w", id, err)
	}

	txn.Commit()
	return nil
}

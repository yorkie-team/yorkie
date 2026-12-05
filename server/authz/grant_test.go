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

package authz_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/server/authz"
	"github.com/yorkie-team/yorkie/server/backend/database"
)

func TestCheckGrantableRole(t *testing.T) {
	tests := []struct {
		granter database.MemberRole
		granted database.MemberRole
		allowed bool
	}{
		{database.Owner, database.Owner, true},
		{database.Owner, database.Admin, true},
		{database.Owner, database.Member, true},
		{database.Admin, database.Owner, false},
		{database.Admin, database.Admin, true},
		{database.Admin, database.Member, true},
		{database.Member, database.Owner, false},
		{database.Member, database.Admin, false},
		{database.Member, database.Member, true},
		{"", database.Member, false},
		{database.Owner, "superuser", false},
	}

	for _, tc := range tests {
		name := string(tc.granter) + " grants " + string(tc.granted)
		t.Run(name, func(t *testing.T) {
			err := authz.CheckGrantableRole(tc.granter, tc.granted)
			if tc.allowed {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, authz.ErrInsufficientPermission)
		})
	}
}

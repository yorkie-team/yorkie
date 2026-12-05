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

package documents_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/database/memory"
	"github.com/yorkie-team/yorkie/server/documents"
)

// SetYSON panics rather than returns on a root it cannot build, and the YSON
// text decoder lets some of those through, so an admin request carrying one
// must be refused as invalid input instead of panicking the handler.
func TestRejectInvalidRoot(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)
	be := &backend.Backend{DB: db}

	ownerID := types.ID("000000000000000000000001")
	project, err := db.CreateProjectInfo(ctx, t.Name(), ownerID)
	assert.NoError(t, err)

	invalidRoots := map[string]string{
		"empty text node": `{"t":Tree({"type":"doc","children":[{"type":"text"}]})}`,
		"text root with children": `{"t":Tree({"type":"text","value":"a",` +
			`"children":[{"type":"text","value":"b"}]})}`,
	}

	for name, text := range invalidRoots {
		var root yson.Object
		assert.NoError(t, yson.Unmarshal(text, &root), name)

		t.Run("create document with "+name+" test", func(t *testing.T) {
			docKey := key.Key("create-" + t.Name())
			_, err := documents.CreateDocument(
				ctx, be, project.ToProject(), ownerID, docKey, root,
			)
			assert.ErrorIs(t, err, yson.ErrInvalidYSON)

			// The root is checked before the document is created.
			_, err = documents.FindDocInfoByKey(ctx, be, project.ToProject(), docKey)
			assert.ErrorIs(t, err, database.ErrDocumentNotFound)
		})

		t.Run("update document with "+name+" test", func(t *testing.T) {
			docKey := key.Key("update-" + t.Name())
			_, err := documents.CreateDocument(
				ctx, be, project.ToProject(), ownerID, docKey, yson.Object{"s": "a"},
			)
			assert.NoError(t, err)
			docInfo, err := documents.FindDocInfoByKey(ctx, be, project.ToProject(), docKey)
			assert.NoError(t, err)

			for _, mode := range []string{
				documents.UpdateModeRootOnly,
				documents.UpdateModeBoth,
			} {
				_, err := documents.UpdateDocument(
					ctx, be, project.ToProject(), docInfo, root, nil, mode,
				)
				assert.ErrorIs(t, err, yson.ErrInvalidYSON, mode)
			}
		})
	}
}

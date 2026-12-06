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

package crdt

// FlatTokensCanRefillForTest exposes FlatTokens.canRefill to the tests of
// package crdt_test.
func FlatTokensCanRefillForTest(z, from *FlatTokens, offset int) bool {
	return z.canRefill(from, offset)
}

// FlatTokensRefillForTest exposes FlatTokens.refill to the tests of package
// crdt_test.
func FlatTokensRefillForTest(z, from *FlatTokens, offset int) error {
	return z.refill(from, offset)
}

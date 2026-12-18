/*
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

package offering

import (
	"runtime"
	"sync"
)

// sourceMemo keeps a value built from a source object for as long as the source is alive. Keys hold the source
// weakly, and a cleanup drops the entry once the source is freed. The value must not point back to its source, or
// the source is never freed.
type sourceMemo[K comparable, S any, V any] struct {
	values sync.Map // K -> V
	// inflight holds the build in progress for each key that missed (K -> *sourceMemoBuild[V]), so concurrent callers
	// that miss the same key wait for one build, as instanceTypesGroup does for List.
	inflight sync.Map
}

type sourceMemoBuild[V any] struct {
	done  chan struct{}
	value V
	built bool
}

// get returns the value stored for key, building and storing it on a miss. The value is shared, so callers must not
// modify it.
func (m *sourceMemo[K, S, V]) get(key K, source *S, build func() V) V {
	if cached, ok := m.values.Load(key); ok {
		return cached.(V)
	}
	b := &sourceMemoBuild[V]{done: make(chan struct{})}
	if running, ok := m.inflight.LoadOrStore(key, b); ok {
		running := running.(*sourceMemoBuild[V])
		<-running.done
		if running.built {
			return running.value
		}
		// The build didn't finish, so this caller builds its own value without storing it
		return build()
	}
	defer func() {
		m.inflight.Delete(key)
		close(b.done)
	}()
	// A build for this key may have finished between the lookup above and claiming the key
	if cached, ok := m.values.Load(key); ok {
		b.value, b.built = cached.(V), true
		return b.value
	}
	b.value, b.built = build(), true
	m.values.Store(key, b.value)
	// The cleanup must not reference source
	runtime.AddCleanup(source, func(key K) { m.values.Delete(key) }, key)
	return b.value
}

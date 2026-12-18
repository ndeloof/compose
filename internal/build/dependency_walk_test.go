/*
   Copyright 2026 Docker Compose CLI authors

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

package build

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"
)

func chainProject() *types.Project {
	return &types.Project{
		Services: types.Services{
			"test1": {Name: "test1", WorkloadSpec: types.WorkloadSpec{DependsOn: map[string]types.ServiceDependency{"test2": {}}}},
			"test2": {Name: "test2", WorkloadSpec: types.WorkloadSpec{DependsOn: map[string]types.ServiceDependency{"test3": {}}}},
			"test3": {Name: "test3"},
		},
	}
}

func TestWalkVisitsTheDependenciesFirst(t *testing.T) {
	var order []string
	err := walkInDependencyOrder(t.Context(), chainProject(), func(_ context.Context, service string) error {
		order = append(order, service)
		return nil
	}, 0)
	assert.NilError(t, err)
	assert.DeepEqual(t, []string{"test3", "test2", "test1"}, order)
}

func TestWalkVisitsAServiceWithManyDependenciesOnce(t *testing.T) {
	dependent := types.ServiceConfig{
		Name: "dependent", WorkloadSpec: types.WorkloadSpec{DependsOn: make(types.DependsOnConfig)},
	}
	project := types.Project{Services: types.Services{"dependent": dependent}}
	for i := range 100 {
		name := "svc_" + strconv.Itoa(i+1)
		dependent.DependsOn[name] = types.ServiceDependency{}
		project.Services[name] = types.ServiceConfig{Name: name}
	}

	var mu sync.Mutex
	seen := map[string]int{}
	err := walkInDependencyOrder(t.Context(), &project, func(_ context.Context, service string) error {
		mu.Lock()
		defer mu.Unlock()
		seen[service]++
		return nil
	}, 0)
	assert.NilError(t, err)

	assert.Check(t, is.Len(seen, 101))
	for svc, count := range seen {
		assert.Equal(t, 1, count, "Service: %s", svc)
	}
}

func TestWalkHonoursTheConcurrencyBound(t *testing.T) {
	project := types.Project{Services: types.Services{}}
	for i := range 20 {
		name := "svc_" + strconv.Itoa(i)
		project.Services[name] = types.ServiceConfig{Name: name}
	}

	var running, peak atomic.Int32
	err := walkInDependencyOrder(t.Context(), &project, func(_ context.Context, _ string) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		return nil
	}, 3)
	assert.NilError(t, err)
	assert.Check(t, peak.Load() <= 3, "at most 3 visits at a time, saw %d", peak.Load())
	assert.Check(t, peak.Load() > 1, "visits of independent services should overlap")
}

func TestWalkStopsAtTheFirstError(t *testing.T) {
	boom := errors.New("boom")
	var visited []string
	err := walkInDependencyOrder(t.Context(), chainProject(), func(_ context.Context, service string) error {
		visited = append(visited, service)
		if service == "test2" {
			return boom
		}
		return nil
	}, 0)
	assert.ErrorIs(t, err, boom)
	assert.DeepEqual(t, []string{"test3", "test2"}, visited) // test1 depends on the failed service
}

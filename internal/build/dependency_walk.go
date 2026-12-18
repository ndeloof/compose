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
	"sync"

	"github.com/compose-spec/compose-go/v2/types"
	"golang.org/x/sync/errgroup"

	"github.com/docker/compose/v5/internal/concurrency"
	"github.com/docker/compose/v5/internal/depgraph"
)

// walkInDependencyOrder applies fn to the services of the project, a service
// only once the services it depends on were visited (leaves first), with at
// most maxConcurrency visits at a time (<=0 means unbounded). It stops at the
// first error.
//
// It is what the classic builder needs, and nothing else walks the services
// this way: every other lifecycle operation is a plan of the reconciler
// (pkg/compose), which orders its operations itself.
func walkInDependencyOrder(ctx context.Context, project *types.Project, fn func(context.Context, string) error, maxConcurrency int) error {
	graph, err := depgraph.NewGraph(project, depgraph.ServiceStopped)
	if err != nil {
		return err
	}
	w := &dependencyWalk{visit: fn, maxConcurrency: maxConcurrency}
	return w.run(ctx, graph)
}

type dependencyWalk struct {
	mu   sync.Mutex
	seen map[string]struct{}

	visit func(context.Context, string) error
	// maxConcurrency bounds concurrent service visits, not concurrent engine
	// calls: it is a correct proxy for --parallel because the classic build
	// makes exactly one engine call per service.
	maxConcurrency int
}

func (w *dependencyWalk) run(ctx context.Context, g *depgraph.Graph) error {
	expect := len(g.Vertices)
	if expect == 0 {
		return nil
	}

	// the errgroup also runs the goroutine that reads nodeCh below, which
	// holds one slot for the whole traversal: add one so that maxConcurrency
	// node visits can still run at once. 0 leaves the errgroup unlimited.
	limit := 0
	if w.maxConcurrency > 0 {
		limit = w.maxConcurrency + 1
	}
	eg, ctx := concurrency.NewErrgroup(ctx, limit)
	nodeCh := make(chan *depgraph.Vertex, expect)
	defer close(nodeCh)
	// nodeCh need to allow n=expect writers while reader goroutine could have returner after ctx.Done
	eg.Go(func() error {
		for {
			select {
			case <-ctx.Done():
				return nil
			case node := <-nodeCh:
				expect--
				if expect == 0 {
					return nil
				}
				w.start(ctx, g, eg, node.GetParents(), nodeCh)
			}
		}
	})

	w.start(ctx, g, eg, g.Leaves(), nodeCh)

	return eg.Wait()
}

// start visits the nodes whose dependencies were all visited.
func (w *dependencyWalk) start(ctx context.Context, graph *depgraph.Graph, eg *errgroup.Group, nodes []*depgraph.Vertex, nodeCh chan *depgraph.Vertex) {
	for _, node := range nodes {
		// Don't start this service yet if one of its dependencies has not been visited.
		if len(graph.FilterChildren(node.Key, depgraph.ServiceStopped)) != 0 {
			continue
		}

		if !w.consume(node.Key) {
			// another worker already visited this node
			continue
		}

		eg.Go(func() error {
			err := w.visit(ctx, node.Service)
			if err == nil {
				graph.UpdateStatus(node.Key, depgraph.ServiceStarted)
			}
			nodeCh <- node
			return err
		})
	}
}

func (w *dependencyWalk) consume(nodeKey string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen == nil {
		w.seen = make(map[string]struct{})
	}
	if _, ok := w.seen[nodeKey]; ok {
		return false
	}
	w.seen[nodeKey] = struct{}{}
	return true
}

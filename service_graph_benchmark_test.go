package fw

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

func BenchmarkServiceOrdering(b *testing.B) {
	for _, shape := range []string{"independent", "star", "chain", "layered", "mixed", "wide_refill"} {
		for _, n := range []int{10, 100, 1000} {
			b.Run(fmt.Sprintf("shape=%s/n=%d", shape, n), func(b *testing.B) {
				edges := make([][]int, n)
				registration := make([]int, n)
				rng := rand.New(rand.NewPCG(73, 196))
				for i := range n {
					registration[i] = n - 1 - i
					switch shape {
					case "star":
						if i > 0 {
							edges[i] = []int{0}
						}
					case "chain":
						if i > 0 {
							edges[i] = []int{i - 1}
						}
					case "layered":
						if i >= 10 {
							previous := (i/10 - 1) * 10
							edges[i] = []int{previous + i%10, previous + (i+1)%10}
						}
					case "mixed":
						if i > 0 {
							for range 3 {
								dependency := rng.IntN(i)
								if !slices.Contains(edges[i], dependency) {
									edges[i] = append(edges[i], dependency)
								}
							}
						}
					case "wide_refill":
						// A chain registered in reverse, then independent services.
						if i < n/2 {
							registration[i] = n/2 - 1 - i
							if i > 0 {
								edges[i] = []int{i - 1}
							}
						} else {
							registration[i] = i
						}
					}
				}
				if shape == "mixed" {
					registration = rng.Perm(n)
				}
				fixture := newServiceOrderingFixture(edges, registration)
				var got []applicationService
				var err error
				b.ReportAllocs()
				for b.Loop() {
					got, err = orderApplicationServices(fixture.services, fixture.registry)
					if err != nil {
						b.Fatal(err)
					}
				}
				if err := fixture.checkOrder(got); err != nil {
					b.Fatal(err)
				}
			})
		}
	}
}

// serviceOrderingFixture is a graph of services. Service i depends on those in
// edges[i], which all have a lower number, and registration lists the services
// in the order they were registered in.
type serviceOrderingFixture struct {
	services     []applicationService
	registry     *ServiceRegistry
	edges        [][]int
	registration []int
}

func newServiceOrderingFixture(edges [][]int, registration []int) serviceOrderingFixture {
	fixture := serviceOrderingFixture{
		registry:     NewServiceRegistry(),
		edges:        edges,
		registration: registration,
	}
	services := make([]applicationService, len(edges))
	keys := make([]reflect.Type, len(edges))
	for i := range edges {
		services[i] = applicationService{Service: &graphService{name: fmt.Sprintf("service-%04d", i)}}
		// Synthetic keys isolate graph ordering from public interface registration.
		keys[i] = reflect.ArrayOf(i+1, reflect.TypeFor[byte]())
		fixture.registry.state.providers[keys[i]] = []serviceProvider{{name: services[i].Name(), service: services[i].Service}}
	}
	for i, dependencies := range edges {
		for _, dependency := range dependencies {
			services[i].dependencies = append(services[i].dependencies, keys[dependency])
		}
	}
	for _, i := range registration {
		fixture.services = append(fixture.services, services[i])
	}
	return fixture
}

// checkOrder returns an error unless dependencies come first, and services
// change places only when one that needs them was registered earlier.
func (f serviceOrderingFixture) checkOrder(got []applicationService) error {
	names := serviceNames(got)
	position := make([]int, len(f.edges))
	for i := range f.edges {
		position[i] = slices.Index(names, fmt.Sprintf("service-%04d", i))
	}
	if len(got) != len(f.edges) || slices.Contains(position, -1) {
		return fmt.Errorf("order = %v, want each of the %d services once", names, len(f.edges))
	}

	// needed[i] is when service i, or the first service that needs it, was
	// registered. Each service takes the place of that one.
	needed := make([]int, len(f.edges))
	for index, i := range f.registration {
		needed[i] = index
	}
	for i, dependencies := range slices.Backward(f.edges) {
		for _, dependency := range dependencies {
			if position[dependency] > position[i] {
				return fmt.Errorf("order = %v, but %d depends on %d", names, i, dependency)
			}
			needed[dependency] = min(needed[dependency], needed[i])
		}
	}
	byPosition := make([]int, len(f.edges))
	for i := range f.edges {
		byPosition[position[i]] = needed[i]
	}
	if !slices.IsSorted(byPosition) {
		return fmt.Errorf("order = %v, which moves a service that nothing before it needs", names)
	}
	return nil
}

package fw

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// orderModules puts each module after those it imports, whatever the order of
// registration. It also returns the imports of each module.
func orderModules(modules []Module) ([]Module, map[ModuleName][]ModuleName, error) {
	byName := make(map[ModuleName]Module, len(modules))
	for index, module := range modules {
		if isNil(module) {
			return nil, nil, fmt.Errorf("module %d is nil", index)
		}
		name := module.Name()
		if strings.TrimSpace(string(name)) == "" {
			return nil, nil, fmt.Errorf("module %d has an empty name", index)
		}
		if _, exists := byName[name]; exists {
			return nil, nil, fmt.Errorf("module name %q is registered more than once", name)
		}
		byName[name] = module
	}

	names := slices.Sorted(maps.Keys(byName))
	importsByName := make(map[ModuleName][]ModuleName, len(modules))
	for _, name := range names {
		imports := slices.Sorted(slices.Values(byName[name].Imports()))
		for index, imported := range imports {
			if strings.TrimSpace(string(imported)) == "" {
				return nil, nil, fmt.Errorf("module %q imports an empty module name", name)
			}
			if index > 0 && imports[index-1] == imported {
				return nil, nil, fmt.Errorf("module %q imports module %q more than once", name, imported)
			}
			if _, exists := byName[imported]; !exists {
				return nil, nil, fmt.Errorf("module %q imports unregistered module %q", name, imported)
			}
		}
		importsByName[name] = imports
	}

	names, err := sortByDependencies(names, importsByName)
	if err != nil {
		return nil, nil, fmt.Errorf("module %w", err)
	}
	ordered := make([]Module, len(names))
	for index, name := range names {
		ordered[index] = byName[name]
	}
	return ordered, importsByName, nil
}

// orderApplicationServices puts each service after those it depends on, and
// otherwise keeps the order of registration.
func orderApplicationServices(services []applicationService, registry *ServiceRegistry) ([]applicationService, error) {
	names := make([]string, len(services))
	positions := make(map[string]int, len(services))
	for index, service := range services {
		names[index] = service.Name()
		positions[names[index]] = index
	}

	dependencies := make(map[string][]string, len(services))
	for index, service := range services {
		name := names[index]
		for _, target := range service.dependencies {
			provider, ok := registry.providerFor(target)
			if !ok {
				return nil, fmt.Errorf("application service %q depends on unregistered provider type %v", name, target)
			}
			if provider.name == name {
				return nil, fmt.Errorf("application service %q depends on itself through provider type %v", name, target)
			}
			if _, ok := provider.service.(Finalizer); !ok && service.finalizes() {
				return nil, fmt.Errorf(
					"finalizer application service %q depends on non-finalizer service %q through provider type %v",
					name,
					provider.name,
					target,
				)
			}
			dependencies[name] = append(dependencies[name], provider.name)
		}
		slices.SortFunc(dependencies[name], func(a, b string) int {
			return cmp.Compare(positions[a], positions[b])
		})
	}

	names, err := sortByDependencies(names, dependencies)
	if err != nil {
		return nil, fmt.Errorf("application service %w", err)
	}
	ordered := make([]applicationService, len(names))
	for index, name := range names {
		ordered[index] = services[positions[name]]
	}
	return ordered, nil
}

// sortByDependencies puts each name after those it depends on. A name changes
// places only when one that needs it comes before it.
func sortByDependencies[T ~string](names []T, dependencies map[T][]T) ([]T, error) {
	sorted := make([]T, 0, len(names))
	placed := make(map[T]bool, len(names)) // false while a name's dependencies are placed
	var path []string

	var place func(T) error
	place = func(name T) error {
		done, started := placed[name]
		if done {
			return nil
		}
		if started {
			cycle := append(path[slices.Index(path, string(name)):], string(name))
			return fmt.Errorf("dependency cycle: %s", strings.Join(cycle, " -> "))
		}
		placed[name] = false
		path = append(path, string(name))
		for _, dependency := range dependencies[name] {
			if err := place(dependency); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		placed[name] = true
		sorted = append(sorted, name)
		return nil
	}
	for _, name := range names {
		if err := place(name); err != nil {
			return nil, err
		}
	}
	return sorted, nil
}

package core

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/downloader"
	"helm.sh/helm/v3/pkg/getter"
	"helm.sh/helm/v3/pkg/registry"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"
)

var (
	// ErrKeyRequired means the place that sets a container's resources could not
	// be determined with certainty. The user has to point at it.
	ErrKeyRequired = errors.New("source key required")
	// ErrUnsupported means the source layout is not handled yet.
	ErrUnsupported = errors.New("unsupported source")
)

// Source locates one workload's origin inside a checked-out repository.
// The format is decided by what is in Path: Chart.yaml means Helm,
// a kustomization file means Kustomize, anything else plain manifests.
type Source struct {
	Root       string              // repository checkout
	Path       string              // application directory inside the repository
	Release    Release             // Helm only
	ValueFiles []string            // Helm only: relative to Path (or to Root with a leading /), later wins, the last one is edited; empty means the chart's values.yaml
	Keys       map[string][]string // Helm only: container → values key given by the user instead of detection
}

// Current returns the workload's resources per container, as Git defines them.
func (s Source) Current(kind, name string) (map[string]map[string]any, error) {
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	all, err := s.render(root)
	if format, _ := s.format(root); err == nil && format == "manifest" {
		// The same file Apply would edit, or an error when two files define the workload.
		_, all, err = s.findManifest(root, kind, name)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]any{}
	for ct, res := range all {
		if ct.Kind == kind && ct.Name == name {
			out[ct.Container] = res
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s/%s not found in %s", kind, name, path.Join(".", s.Path))
	}
	return out, nil
}

// Apply edits the source file and returns its path relative to the repository.
// Nothing is written unless the result is verified.
func (s Source) Apply(target Container, changes Changes) (string, error) {
	// os.Root refuses paths and symlinks that leave the repository.
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return "", err
	}
	defer root.Close()
	format, err := s.format(root)
	if err != nil {
		return "", err
	}
	switch format {
	case "helm":
		files := s.valueFiles()
		file := files[len(files)-1]
		base, err := readValues(root, files[:len(files)-1])
		if err != nil {
			return "", err
		}
		src, err := root.ReadFile(file)
		if err != nil {
			return "", err
		}
		chartDir, err := s.chartDir()
		if err != nil {
			return "", err
		}
		out, err := Apply(chartDir, base, src, s.Release, target, s.Keys[target.Container], changes)
		if err != nil {
			return "", err
		}
		return file, root.WriteFile(file, out, 0o644)
	case "kustomize":
		return s.applyKustomize(root, target, changes)
	}
	file, _, err := s.findManifest(root, target.Kind, target.Name)
	if err != nil {
		return "", err
	}
	src, err := root.ReadFile(file)
	if err != nil {
		return "", err
	}
	out, err := ApplyManifest(src, target, changes)
	if err != nil {
		return "", err
	}
	return file, root.WriteFile(file, out, 0o644)
}

func (s Source) format(root *os.Root) (string, error) {
	for _, f := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		if _, err := root.Stat(path.Join(".", s.Path, f)); err == nil {
			return "kustomize", nil
		}
	}
	_, err := root.Stat(path.Join(".", s.Path, "Chart.yaml"))
	if err == nil {
		return "helm", nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return "manifest", nil
}

// render returns the resources of every container the source produces.
func (s Source) render(root *os.Root) (map[Container]map[string]any, error) {
	format, err := s.format(root)
	if err != nil {
		return nil, err
	}
	switch format {
	case "helm":
		vals, err := readValues(root, s.valueFiles())
		if err != nil {
			return nil, err
		}
		chartDir, err := s.chartDir()
		if err != nil {
			return nil, err
		}
		return Render(chartDir, vals, s.Release)
	case "kustomize":
		return s.renderKustomize()
	}
	out := map[Container]map[string]any{}
	err = s.eachYAML(root, false, func(_ string, src []byte) bool {
		if all, err := ManifestResources(src); err == nil {
			for ct, res := range all {
				out[ct] = res
			}
		}
		return true
	})
	return out, err
}

// inRoot reports whether p, after resolving symbolic links, is inside the repository.
func (s Source) inRoot(p string) bool {
	rootDir, err := filepath.EvalSymlinks(s.Root)
	if err != nil {
		return false
	}
	to, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootDir, to)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// checkLinks refuses a repository that contains a symbolic link to somewhere outside it.
// Helm and Kustomize read with plain file access and follow links, so such a link would let
// a template read any file the process can (.Files.Get) and show it in a proposal. The whole
// repository is checked, not only Path: a link inside Path may lead to a directory elsewhere
// in the repository that holds the link out.
// shortcut: walks the repository on every render; cache per checkout if large repositories make it slow
func (s Source) checkLinks() error {
	return filepath.WalkDir(s.Root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == ".git":
			return fs.SkipDir
		case d.Type()&fs.ModeSymlink != 0 && !s.inRoot(p):
			return fmt.Errorf("%w: %s is a symbolic link that leaves the repository", ErrUnsupported, strings.TrimPrefix(p, s.Root))
		}
		return nil
	})
}

// chartDir returns the chart's directory, ready to load.
func (s Source) chartDir() (string, error) {
	if err := s.checkLinks(); err != nil {
		return "", err
	}
	dir := filepath.Join(s.Root, s.Path)
	// A file:// dependency is packaged from wherever it points, which must be this repository too.
	meta, err := chartutil.LoadChartfile(filepath.Join(dir, "Chart.yaml"))
	if err != nil {
		return "", err
	}
	for _, dep := range meta.Dependencies {
		if local, ok := strings.CutPrefix(dep.Repository, "file://"); ok && (filepath.IsAbs(local) || !s.inRoot(filepath.Join(dir, local))) {
			return "", fmt.Errorf("%w: chart dependency %s is outside the repository (%s)", ErrUnsupported, dep.Name, dep.Repository)
		}
	}
	return dir, EnsureDependencies(dir)
}

// findManifest returns the file in Path that defines the workload, and what that file holds.
// A workload defined in two files is refused: which one is deployed cannot be known from here.
func (s Source) findManifest(root *os.Root, kind, name string) (string, map[Container]map[string]any, error) {
	var file string
	var found map[Container]map[string]any
	var dup error
	err := s.eachYAML(root, false, func(f string, src []byte) bool {
		all, err := ManifestResources(src)
		if err != nil {
			return true
		}
		for ct := range all {
			if ct.Kind == kind && ct.Name == name {
				if file != "" && file != f {
					dup = fmt.Errorf("%w: %s/%s is defined in both %s and %s; point the binding's path at a directory that holds one of them", ErrKeyRequired, kind, name, file, f)
					return false
				}
				file, found = f, all
			}
		}
		return true
	})
	if dup != nil {
		return "", nil, dup
	}
	if err == nil && file == "" {
		err = fmt.Errorf("%s/%s not found in %s", kind, name, path.Join(".", s.Path))
	}
	return file, found, err
}

// eachYAML calls fn for every YAML file under Path, in name order, until fn returns false.
func (s Source) eachYAML(root *os.Root, recursive bool, fn func(file string, src []byte) bool) error {
	dir := path.Join(".", s.Path)
	stop := errors.New("stop")
	err := fs.WalkDir(root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && !recursive {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".yaml") && !strings.HasSuffix(p, ".yml") {
			return nil
		}
		src, err := root.ReadFile(p)
		if err != nil {
			return nil // unreadable (for example a symlink out of the repository): not ours to edit
		}
		if !fn(p, src) {
			return stop
		}
		return nil
	})
	if err == stop {
		return nil
	}
	return err
}

// renderKustomize builds the kustomization.
func (s Source) renderKustomize() (map[Container]map[string]any, error) {
	if err := s.checkLinks(); err != nil {
		return nil, err
	}
	// shortcut: remote bases are fetched as kustomize does by default; forbid them here if the
	// operator must not reach hosts named by repository content
	m, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), filepath.Join(s.Root, s.Path))
	if err != nil {
		return nil, fmt.Errorf("kustomize build: %w", err)
	}
	out := map[Container]map[string]any{}
	for _, res := range m.Resources() {
		doc, err := res.Map()
		if err != nil {
			return nil, err
		}
		workloadContainers(doc, out)
	}
	return out, nil
}

// applyKustomize tries each place under Path that mentions the container (a patch or the
// resource itself) and keeps the first edit that the build confirms. The workload's name in
// the files can differ from the built one (namePrefix and friends), so the build decides.
func (s Source) applyKustomize(root *os.Root, target Container, changes Changes) (string, error) {
	before, err := s.renderKustomize()
	if err != nil {
		return "", err
	}
	if _, ok := before[target]; !ok {
		return "", fmt.Errorf("%s is not in the kustomize build output", target)
	}
	// Collect the files first, so that the ones the kustomization lists as patches are tried
	// before the rest: when a patch and the resource it patches both sit under Path, the
	// patch is where the overlay's author put the sizing.
	type candidate struct {
		file string
		src  []byte
	}
	var files []candidate
	err = s.eachYAML(root, true, func(file string, src []byte) bool {
		files = append(files, candidate{file, src})
		return true
	})
	patches := s.kustomizePatches(root)
	sort.SliceStable(files, func(a, b int) bool { return patches[files[a].file] && !patches[files[b].file] })
	var edited string
	for _, f := range files {
		file, src := f.file, f.src
		docs, err := ManifestResources(src)
		if err != nil {
			continue
		}
		var cands []Container
		for inFile := range docs {
			if inFile.Kind == target.Kind && inFile.Container == target.Container {
				cands = append(cands, inFile)
			}
		}
		sort.Slice(cands, func(a, b int) bool { return cands[a].Name < cands[b].Name }) // same input, same edit
		for _, inFile := range cands {
			out, err := ApplyManifest(src, inFile, changes)
			if err != nil || root.WriteFile(file, out, 0o644) != nil {
				continue
			}
			if s.kustomizeConfirms(before, target, changes) {
				edited = file
				break
			}
			root.WriteFile(file, src, 0o644) // revert: the edit had no effect or touched something else
		}
		if edited != "" {
			break
		}
	}
	if err != nil {
		return "", err
	}
	if edited == "" {
		return "", fmt.Errorf("%w: no file under %s sets the resources of %s; add a patch for this container there", ErrKeyRequired, path.Join(".", s.Path), target)
	}
	return edited, nil
}

// kustomizePatches returns the files that the kustomization in Path lists as patches,
// as repository-relative paths.
func (s Source) kustomizePatches(root *os.Root) map[string]bool {
	out := map[string]bool{}
	for _, name := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		src, err := root.ReadFile(path.Join(".", s.Path, name))
		if err != nil {
			continue
		}
		var k struct {
			Patches []struct {
				Path string `json:"path"`
			} `json:"patches"`
			PatchesStrategicMerge []string `json:"patchesStrategicMerge"`
		}
		if yaml.Unmarshal(src, &k) != nil {
			continue
		}
		for _, p := range k.Patches {
			if p.Path != "" {
				out[path.Join(".", s.Path, p.Path)] = true
			}
		}
		for _, p := range k.PatchesStrategicMerge {
			if !strings.Contains(p, "\n") { // an inline patch is not a file
				out[path.Join(".", s.Path, p)] = true
			}
		}
	}
	return out
}

func (s Source) kustomizeConfirms(before map[Container]map[string]any, target Container, changes Changes) bool {
	after, err := s.renderKustomize()
	if err != nil {
		return false
	}
	return verify(before, after, target, changes) == nil
}

// valueFiles returns the values files as repository-relative paths.
func (s Source) valueFiles() []string {
	if len(s.ValueFiles) == 0 {
		return []string{path.Join(".", s.Path, "values.yaml")}
	}
	out := make([]string, len(s.ValueFiles))
	for i, f := range s.ValueFiles {
		if strings.HasPrefix(f, "/") {
			out[i] = path.Join(".", f)
		} else {
			out[i] = path.Join(".", s.Path, f)
		}
	}
	return out
}

func readValues(root *os.Root, files []string) (map[string]any, error) {
	vals := map[string]any{}
	for _, f := range files {
		src, err := root.ReadFile(f)
		if err != nil {
			return nil, err
		}
		v, err := ReadValues(src)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		vals = mergeMaps(vals, v)
	}
	return vals, nil
}

// EnsureDependencies downloads the chart's dependencies into charts/ when they are
// not vendored in the repository. It follows Chart.lock when there is one.
func EnsureDependencies(chartDir string) error {
	c, err := loader.Load(chartDir)
	if err != nil {
		return err
	}
	if action.CheckDependencies(c, c.Metadata.Dependencies) == nil {
		return nil
	}
	cache, err := os.MkdirTemp("", "resizeback-helm-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cache)
	reg, err := registry.NewClient()
	if err != nil {
		return err
	}
	// shortcut: fetches from whatever repositories Chart.yaml names, as `helm dependency build`
	// does; add an allow-list here if the operator must not reach arbitrary hosts
	m := &downloader.Manager{
		Out: io.Discard, ChartPath: chartDir, Getters: getter.All(cli.New()), RegistryClient: reg,
		RepositoryConfig: filepath.Join(cache, "repositories.yaml"), RepositoryCache: cache,
	}
	if err := m.Build(); err != nil {
		return fmt.Errorf("chart dependencies: %w", err)
	}
	return nil
}

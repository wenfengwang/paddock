// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/evanw/esbuild/pkg/api"
)

type Module struct {
	Code     []byte
	Inputs   []string
	Packages []string
	Digest   string
}

const (
	primitives    = "@paddockai/primitives"
	sourcesModule = primitives + "/sources"
	maxSource     = 2 << 20

	inTree    = "agent"
	inPaddock = "paddock"

	nowhere = "/dev/null/agent"

	requireBanner = `import { createRequire as __paddockCreateRequire } from "node:module"; const require = __paddockCreateRequire(import.meta.url);`
)

//go:embed primitives/sources.js
var sourcesCode string

var builtins = words(`assert assert/strict async_hooks buffer child_process cluster console constants crypto dgram
	diagnostics_channel dns dns/promises domain events fs fs/promises http http2 https inspector inspector/promises module net os path
	path/posix path/win32 perf_hooks process punycode querystring readline readline/promises repl stream stream/consumers stream/promises
	stream/web string_decoder sys timers timers/promises tls trace_events tty url util util/types v8 vm wasi worker_threads zlib`)

func words(list string) map[string]bool {
	out := map[string]bool{}
	for w := range strings.FieldsSeq(list) {
		out[w] = true
	}
	return out
}

type bundler struct {
	x *index

	mu       sync.Mutex
	size     int64
	sources  map[string]string
	links    map[string]bool
	imported map[string]bool
	lock     map[string]bool
	noLock   string
}

func bundle(t Tree, file string) (*Module, []string, error) {
	b := &bundler{x: indexOf(t), sources: map[string]string{}, links: map[string]bool{}, imported: map[string]bool{}}
	res := api.Build(api.BuildOptions{
		EntryPoints:   []string{"entry"},
		Bundle:        true,
		Format:        api.FormatESModule,
		Platform:      api.PlatformNode,
		Engines:       []api.Engine{{Name: api.EngineNode, Version: "22"}},
		AbsWorkingDir: nowhere,
		Outfile:       nowhere + "/out.mjs",
		Sourcemap:     api.SourceMapExternal,
		Metafile:      true,
		Banner:        map[string]string{"js": requireBanner},
		Charset:       api.CharsetUTF8,
		LegalComments: api.LegalCommentsNone,
		Loader:        map[string]api.Loader{".md": api.LoaderText},
		TsconfigRaw:   "{}",
		LogLevel:      api.LogLevelSilent,
		Plugins:       []api.Plugin{{Name: "agentdir", Setup: b.setup(file)}},
	})
	if len(res.Errors) > 0 {
		return nil, limited(messages(file, res.Errors)), nil
	}
	m := &Module{Packages: slices.Sorted(maps.Keys(b.imported))}
	var sourceMap []byte
	for _, f := range res.OutputFiles {
		if strings.HasSuffix(f.Path, ".map") {
			sourceMap = f.Contents
		} else {
			m.Code = f.Contents
		}
	}
	var meta struct {
		Outputs map[string]struct {
			Exports    []string `json:"exports"`
			EntryPoint string   `json:"entryPoint"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal([]byte(res.Metafile), &meta); err != nil {
		return nil, nil, fmt.Errorf("read the metafile of esbuild: %w", err)
	}
	for _, out := range meta.Outputs {
		if out.EntryPoint != "" && !slices.Contains(out.Exports, "default") {
			return nil, []string{quote(file) + " has no default export, so there is nothing to run. Write export default in front of the function."}, nil
		}
	}
	sum := sha256.Sum256(m.Code)
	m.Digest = "sha256:" + hex.EncodeToString(sum[:])
	comment, err := b.sourceMap(sourceMap)
	if err != nil {
		return nil, nil, fmt.Errorf("read the source map of esbuild: %w", err)
	}
	m.Code = append(m.Code, comment...)
	m.Inputs, err = b.inputs()
	return m, nil, err
}

var plainNames = strings.NewReplacer(`"`+inTree+":", `"`, `"`+inPaddock+":", `"`)

func messages(file string, list []api.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		at := quote(file)
		if l := m.Location; l != nil {
			at = fmt.Sprintf("%s:%d:%d", quote(strings.TrimPrefix(l.File, inTree+":")), l.Line, l.Column+1)
		}
		out[i] = at + " " + plainNames.Replace(m.Text)
	}
	return out
}

func (b *bundler) sourceMap(raw []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	var sources, contents []string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(m["sources"], &sources); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(m["sourcesContent"], &contents); err != nil {
		return nil, err
	}
	for i, s := range sources {
		if p, ok := strings.CutPrefix(s, inTree+":"); ok {
			sources[i], contents[i] = p, b.sources[p]
		} else {
			sources[i] = strings.TrimPrefix(s, inPaddock+":")
		}
	}
	m["sources"], _ = json.Marshal(sources)
	m["sourcesContent"], _ = json.Marshal(contents)
	out, err := json.Marshal(m)
	return []byte("//# sourceMappingURL=data:application/json;base64," + base64.StdEncoding.EncodeToString(out) + "\n"), err
}

func (b *bundler) setup(file string) func(api.PluginBuild) {
	return func(build api.PluginBuild) {
		build.OnResolve(api.OnResolveOptions{Filter: ".*"}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if a.Kind == api.ResolveEntryPoint {
				return b.found(file), nil
			}
			return b.resolve(a), nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: ".*"}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			if a.Namespace == inPaddock {
				return api.OnLoadResult{Contents: &sourcesCode, Loader: api.LoaderJS}, nil
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.load(a.Path), nil
		})
	}
}

func unresolved(format string, args ...any) api.OnResolveResult {
	return api.OnResolveResult{Errors: []api.Message{{Text: fmt.Sprintf(format, args...)}}}
}

var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

func (b *bundler) resolve(a api.OnResolveArgs) api.OnResolveResult {
	p := a.Path
	switch {
	case strings.HasPrefix(p, "node:") || builtins[p]:
		return api.OnResolveResult{Path: p, External: true}
	case p == "." || p == ".." || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../"):
		return b.relative(a)
	case strings.HasPrefix(p, "/"):
		return unresolved("%q is an absolute path. Import a file of this directory by its path from this file, such as \"./lib/github.ts\".", p)
	case p == "" || schemeRE.MatchString(p) || strings.HasPrefix(p, "#"):
		return unresolved("%q cannot be imported. A function imports files of this directory, npm packages, %s and Node's own modules.", p, sourcesModule)
	case p == sourcesModule:
		return api.OnResolveResult{Path: p, Namespace: inPaddock}
	case p == primitives+"/testing":
		return unresolved("%q is for tests and cannot be part of a function.", p)
	case p == primitives || strings.HasPrefix(p, primitives+"/"):
		return unresolved("There is no %q. There is %s.", p, sourcesModule)
	}
	name := packageName(p)
	if err := b.readLock(); err != nil {
		return unresolved("%v", err)
	}
	if b.noLock != "" {
		return unresolved("%q is an npm package, and %s. Run npm install %s, and commit package.json and package-lock.json.", name, b.noLock, name)
	}
	if !b.lock[name] {
		return unresolved("%q is an npm package that package-lock.json does not have. Run npm install %s, and commit package.json and package-lock.json.", name, name)
	}
	b.imported[name] = true
	return api.OnResolveResult{Path: p, External: true}
}

func packageName(p string) string {
	parts := strings.SplitN(p, "/", 3)
	if strings.HasPrefix(p, "@") && len(parts) > 1 {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

func (b *bundler) readLock() error {
	if b.lock != nil || b.noLock != "" {
		return nil
	}
	if ok, err := b.x.isFile("package.json"); err != nil {
		return err
	} else if !ok {
		b.noLock = "there is no package.json"
		return nil
	}
	raw, ok, err := b.x.open("package-lock.json")
	if err != nil {
		return err
	}
	var lock struct {
		Packages     map[string]json.RawMessage `json:"packages"`
		Dependencies map[string]json.RawMessage `json:"dependencies"`
	}
	switch {
	case !ok:
		b.noLock = "there is no package-lock.json, which says what to install"
	case json.Unmarshal(raw, &lock) != nil:
		b.noLock = "package-lock.json is not valid JSON"
	default:
		b.lock = map[string]bool{}
		for p := range lock.Packages {
			if name, ok := strings.CutPrefix(p, "node_modules/"); ok {
				b.lock[name] = true
			}
		}
		for name := range lock.Dependencies {
			b.lock[name] = true
		}
	}
	return nil
}

func (b *bundler) relative(a api.OnResolveArgs) api.OnResolveResult {
	p := path.Join(path.Dir(a.Importer), a.Path)
	if p == ".." || strings.HasPrefix(p, "../") {
		return unresolved("%q is outside this directory. Move the file inside, and import it from there.", a.Path)
	}
	found, err := b.probe(p)
	if err != nil {
		return unresolved("%v", err)
	}
	if found == "" {
		return unresolved("No file matches %q. Add it, or correct the path.%s", a.Path, b.x.suggest(p))
	}
	return b.found(found)
}

func (b *bundler) found(p string) api.OnResolveResult {
	real, via, _, err := b.x.trace(p)
	if err != nil {
		return unresolved("%v", err)
	}
	for _, link := range via {
		b.links[link] = true
	}
	return api.OnResolveResult{Path: real, Namespace: inTree}
}

var typeScript = map[string]string{".js": ".ts", ".mjs": ".mts", ".cjs": ".cts"}

func (b *bundler) probe(p string) (string, error) {
	tries := []string{p}
	if ts := typeScript[path.Ext(p)]; ts != "" {
		tries = append(tries, strings.TrimSuffix(p, path.Ext(p))+ts)
	}
	for _, base := range []string{p, path.Join(p, "index")} {
		for _, ext := range []string{".ts", ".mts", ".cts", ".js", ".mjs", ".cjs", ".json"} {
			tries = append(tries, base+ext)
		}
	}
	for _, try := range tries {
		if ok, err := b.x.isFile(try); ok || err != nil {
			return try, err
		}
	}
	return "", nil
}

var sourceMapRE = regexp.MustCompile(`(//|/\*)([#@])( sourceMappingURL=)`)

func (b *bundler) load(p string) api.OnLoadResult {
	fail := func(format string, args ...any) api.OnLoadResult {
		return api.OnLoadResult{Errors: []api.Message{{Text: fmt.Sprintf(format, args...)}}}
	}
	code := isModule(p, modules)
	if !code && !slices.Contains([]string{".json", ".md", ".txt"}, path.Ext(p)) {
		return fail("%s cannot be imported. A function imports %s, .json, .md and .txt files.", quote(p), strings.Join(modules, ", "))
	}
	raw, ok, err := b.x.open(p)
	if err != nil {
		return fail("%v", err)
	}
	if !ok {
		return fail("There is no file %s.", quote(p))
	}
	if b.size += int64(len(raw)); b.size > maxSource {
		return fail("The function and what it imports are more than %s. Take out what it does not need.", size(maxSource))
	}
	text := string(raw)
	b.sources[p] = text
	if code {
		text = sourceMapRE.ReplaceAllStringFunc(text, func(m string) string {
			return m[:2] + map[byte]string{'#': `\x23`, '@': `\x40`}[m[2]] + m[3:]
		})
		if unknown := unknownImports(p, text); len(unknown) > 0 {
			return api.OnLoadResult{Errors: unknown}
		}
	}
	return api.OnLoadResult{Contents: &text, Loader: api.LoaderDefault}
}

func unknownImports(p, text string) []api.Message {
	loader := api.LoaderTS
	if strings.HasSuffix(p, "js") {
		loader = api.LoaderJS
	}
	res := api.Transform(text, api.TransformOptions{
		Loader:      loader,
		Format:      api.FormatCommonJS,
		Sourcefile:  p,
		TsconfigRaw: "{}",
		LogLevel:    api.LogLevelSilent,
		LogOverride: map[string]api.LogLevel{"unsupported-dynamic-import": api.LogLevelError, "unsupported-require-call": api.LogLevelError},
	})
	var out []api.Message
	for _, m := range res.Errors {
		call := map[string]string{"unsupported-dynamic-import": "import()", "unsupported-require-call": "require()"}[m.ID]
		if call == "" {
			continue
		}
		m.Text = "This " + call + " has a path that is known only when it runs, so the file cannot be made part of the function. Write the path out as a string."
		if m.Location != nil {
			m.Location.File, m.Location.Namespace = p, inTree
		}
		out = append(out, m)
	}
	return out
}

var importRE = regexp.MustCompile(`\b(?:from|import)\s*\(?\s*["'](\.\.?/[^"'\n]+)["']`)

func (b *bundler) inputs() ([]string, error) {
	todo := slices.Collect(maps.Keys(b.sources))
	for len(todo) > 0 {
		p := todo[0]
		if todo = todo[1:]; !isModule(p, modules) {
			continue
		}
		for _, g := range importRE.FindAllStringSubmatch(b.sources[p], -1) {
			to, err := b.probe(path.Join(path.Dir(p), g[1]))
			if err != nil {
				return nil, err
			}
			if to == "" {
				continue
			}
			real := b.found(to).Path
			if _, ok := b.sources[real]; ok {
				continue
			}
			raw, _, err := b.x.open(real)
			if err != nil {
				return nil, err
			}
			b.sources[real] = string(raw)
			todo = append(todo, real)
		}
	}
	for link := range b.links {
		b.sources[link] = ""
	}
	return slices.Sorted(maps.Keys(b.sources)), nil
}

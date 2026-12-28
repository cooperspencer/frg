package forge

import (
	"cmp"
	"context"
	"errors"
	"math"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

const (
	maxLanguageFiles = 50_000
	maxLangCacheSize = 512
	otherLangColor   = "#8b949e"
)

// LanguageStat describes a programming language's share of a repository.
type LanguageStat struct {
	Name    string  `json:"name"`
	Bytes   int64   `json:"bytes"`
	Percent float64 `json:"percent"`
	Color   string  `json:"color"`
}

type langDef struct {
	name  string
	color string
}

// Language definitions & GitHub Linguist standard hex colors.
var (
	langGo            = langDef{"Go", "#00ADD8"}
	langRust          = langDef{"Rust", "#dea584"}
	langPython        = langDef{"Python", "#3572A5"}
	langJavaScript    = langDef{"JavaScript", "#f1e05a"}
	langTypeScript    = langDef{"TypeScript", "#3178c6"}
	langC             = langDef{"C", "#555555"}
	langCPP           = langDef{"C++", "#f34b7d"}
	langCSharp        = langDef{"C#", "#178600"}
	langJava          = langDef{"Java", "#b07219"}
	langKotlin        = langDef{"Kotlin", "#A97BFF"}
	langSwift         = langDef{"Swift", "#F05138"}
	langRuby          = langDef{"Ruby", "#701516"}
	langPHP           = langDef{"PHP", "#4F5D95"}
	langShell         = langDef{"Shell", "#89e051"}
	langPowerShell    = langDef{"PowerShell", "#012456"}
	langHTML          = langDef{"HTML", "#e34c26"}
	langCSS           = langDef{"CSS", "#663399"}
	langSCSS          = langDef{"SCSS", "#c6538c"}
	langLess          = langDef{"Less", "#1d365d"}
	langVue           = langDef{"Vue", "#41b883"}
	langSvelte        = langDef{"Svelte", "#ff3e00"}
	langAstro         = langDef{"Astro", "#ff5a03"}
	langNix           = langDef{"Nix", "#7e7eff"}
	langZig           = langDef{"Zig", "#ec915c"}
	langLua           = langDef{"Lua", "#000080"}
	langPerl          = langDef{"Perl", "#0298c3"}
	langR             = langDef{"R", "#198CE7"}
	langScala         = langDef{"Scala", "#c22d40"}
	langElixir        = langDef{"Elixir", "#6e4a7e"}
	langErlang        = langDef{"Erlang", "#B83998"}
	langHaskell       = langDef{"Haskell", "#5e5086"}
	langOCaml         = langDef{"OCaml", "#ef7a08"}
	langClojure       = langDef{"Clojure", "#db5855"}
	langDart          = langDef{"Dart", "#00B4AB"}
	langJulia         = langDef{"Julia", "#a270ba"}
	langGroovy        = langDef{"Groovy", "#4298b8"}
	langObjC          = langDef{"Objective-C", "#438eff"}
	langAssembly      = langDef{"Assembly", "#6E4C13"}
	langSQL           = langDef{"SQL", "#e38c00"}
	langDockerfile    = langDef{"Dockerfile", "#384d54"}
	langMakefile      = langDef{"Makefile", "#427819"}
	langCMake         = langDef{"CMake", "#DA3434"}
	langMeson         = langDef{"Meson", "#007800"}
	langJust          = langDef{"Just", "#384d54"}
	langHCL           = langDef{"HCL", "#844FBA"}
	langProtobuf      = langDef{"Protocol Buffers", "#4b5563"}
	langGraphQL       = langDef{"GraphQL", "#e10098"}
	langSolidity      = langDef{"Solidity", "#AA6746"}
	langGleam         = langDef{"Gleam", "#ffaff3"}
	langOdin          = langDef{"Odin", "#60AFFE"}
	langNim           = langDef{"Nim", "#ffc200"}
	langCrystal       = langDef{"Crystal", "#000100"}
	langV             = langDef{"V", "#4f87c4"}
	langTcl           = langDef{"Tcl", "#e4cc98"}
	langFortran       = langDef{"Fortran", "#4d41b1"}
	langCOBOL         = langDef{"COBOL", "#4e6a9c"}
	langAda           = langDef{"Ada", "#02f88c"}
	langVerilog       = langDef{"Verilog", "#b2b7f8"}
	langSystemVerilog = langDef{"SystemVerilog", "#DAE1C2"}
	langVHDL          = langDef{"VHDL", "#adb2cb"}
	langWGSL          = langDef{"WGSL", "#1a5e9a"}
	langGLSL          = langDef{"GLSL", "#5686a5"}
	langCUDA          = langDef{"CUDA", "#3A4E3A"}
	langTypst         = langDef{"Typst", "#239dad"}
	langTeX           = langDef{"TeX", "#3D6117"}
	langStarlark      = langDef{"Starlark", "#76d275"}
	langCUE           = langDef{"CUE", "#5886E1"}
	langDhall         = langDef{"Dhall", "#dfafff"}
	langJsonnet       = langDef{"Jsonnet", "#0064bd"}
	langRPMSpec       = langDef{"RPM Spec", "#cc0000"}
	langBatchfile     = langDef{"Batchfile", "#C1F12E"}
	langAwk           = langDef{"Awk", "#c30e9b"}
	langFish          = langDef{"Fish", "#4aae47"}
	langFSharp        = langDef{"F#", "#b845fc"}
	langCommonLisp    = langDef{"Common Lisp", "#3fb68b"}
	langScheme        = langDef{"Scheme", "#1e4aec"}
	langEmacsLisp     = langDef{"Emacs Lisp", "#c065db"}
	langVimScript     = langDef{"Vim Script", "#199f4b"}
	langElm           = langDef{"Elm", "#60B5CC"}
	langPureScript    = langDef{"PureScript", "#1D222D"}
	langD             = langDef{"D", "#ba595e"}
	langPascal        = langDef{"Pascal", "#E3F171"}
	langVala          = langDef{"Vala", "#a56de2"}
)

var langByExt = map[string]langDef{
	".go":        langGo,
	".rs":        langRust,
	".py":        langPython,
	".pyi":       langPython,
	".pyw":       langPython,
	".js":        langJavaScript,
	".mjs":       langJavaScript,
	".cjs":       langJavaScript,
	".jsx":       langJavaScript,
	".ts":        langTypeScript,
	".mts":       langTypeScript,
	".cts":       langTypeScript,
	".tsx":       langTypeScript,
	".c":         langC,
	".h":         langC,
	".cc":        langCPP,
	".cpp":       langCPP,
	".cxx":       langCPP,
	".c++":       langCPP,
	".hh":        langCPP,
	".hpp":       langCPP,
	".hxx":       langCPP,
	".h++":       langCPP,
	".ipp":       langCPP,
	".cs":        langCSharp,
	".java":      langJava,
	".kt":        langKotlin,
	".kts":       langKotlin,
	".swift":     langSwift,
	".rb":        langRuby,
	".rake":      langRuby,
	".gemspec":   langRuby,
	".php":       langPHP,
	".phtml":     langPHP,
	".sh":        langShell,
	".bash":      langShell,
	".zsh":       langShell,
	".ksh":       langShell,
	".ps1":       langPowerShell,
	".psm1":      langPowerShell,
	".psd1":      langPowerShell,
	".html":      langHTML,
	".htm":       langHTML,
	".xhtml":     langHTML,
	".css":       langCSS,
	".scss":      langSCSS,
	".sass":      langSCSS,
	".less":      langLess,
	".vue":       langVue,
	".svelte":    langSvelte,
	".astro":     langAstro,
	".nix":       langNix,
	".zig":       langZig,
	".lua":       langLua,
	".pl":        langPerl,
	".pm":        langPerl,
	".r":         langR,
	".scala":     langScala,
	".sc":        langScala,
	".ex":        langElixir,
	".exs":       langElixir,
	".erl":       langErlang,
	".hrl":       langErlang,
	".hs":        langHaskell,
	".lhs":       langHaskell,
	".ml":        langOCaml,
	".mli":       langOCaml,
	".clj":       langClojure,
	".cljs":      langClojure,
	".cljc":      langClojure,
	".edn":       langClojure,
	".dart":      langDart,
	".jl":        langJulia,
	".groovy":    langGroovy,
	".gradle":    langGroovy,
	".m":         langObjC,
	".mm":        langObjC,
	".s":         langAssembly,
	".asm":       langAssembly,
	".nasm":      langAssembly,
	".sql":       langSQL,
	".mk":        langMakefile,
	".mak":       langMakefile,
	".cmake":     langCMake,
	".just":      langJust,
	".tf":        langHCL,
	".tfvars":    langHCL,
	".hcl":       langHCL,
	".proto":     langProtobuf,
	".graphql":   langGraphQL,
	".gql":       langGraphQL,
	".sol":       langSolidity,
	".gleam":     langGleam,
	".odin":      langOdin,
	".nim":       langNim,
	".cr":        langCrystal,
	".v":         langV,
	".tcl":       langTcl,
	".f":         langFortran,
	".f90":       langFortran,
	".f95":       langFortran,
	".f03":       langFortran,
	".for":       langFortran,
	".cob":       langCOBOL,
	".cbl":       langCOBOL,
	".adb":       langAda,
	".ads":       langAda,
	".sv":        langSystemVerilog,
	".svh":       langSystemVerilog,
	".vh":        langVerilog,
	".vhd":       langVHDL,
	".vhdl":      langVHDL,
	".wgsl":      langWGSL,
	".glsl":      langGLSL,
	".vert":      langGLSL,
	".frag":      langGLSL,
	".comp":      langGLSL,
	".cu":        langCUDA,
	".cuh":       langCUDA,
	".typ":       langTypst,
	".tex":       langTeX,
	".sty":       langTeX,
	".cls":       langTeX,
	".bzl":       langStarlark,
	".star":      langStarlark,
	".cue":       langCUE,
	".dhall":     langDhall,
	".jsonnet":   langJsonnet,
	".libsonnet": langJsonnet,
	".spec":      langRPMSpec,
	".bat":       langBatchfile,
	".cmd":       langBatchfile,
	".awk":       langAwk,
	".fish":      langFish,
	".fs":        langFSharp,
	".fsi":       langFSharp,
	".fsx":       langFSharp,
	".lisp":      langCommonLisp,
	".lsp":       langCommonLisp,
	".cl":        langCommonLisp,
	".scm":       langScheme,
	".ss":        langScheme,
	".el":        langEmacsLisp,
	".vim":       langVimScript,
	".elm":       langElm,
	".purs":      langPureScript,
	".d":         langD,
	".pas":       langPascal,
	".pp":        langPascal,
	".vala":      langVala,
}

var langByFilename = map[string]langDef{
	"dockerfile":        langDockerfile,
	"containerfile":     langDockerfile,
	"makefile":          langMakefile,
	"gnumakefile":       langMakefile,
	"bsdmakefile":       langMakefile,
	"cmakelists.txt":    langCMake,
	"meson.build":       langMeson,
	"meson_options.txt": langMeson,
	"justfile":          langJust,
	".justfile":         langJust,
	"jenkinsfile":       langGroovy,
	"rakefile":          langRuby,
	"gemfile":           langRuby,
	"podfile":           langRuby,
	"fastfile":          langRuby,
	"brewfile":          langRuby,
	"vagrantfile":       langRuby,
	"build":             langStarlark,
	"build.bazel":       langStarlark,
	"workspace":         langStarlark,
	"workspace.bazel":   langStarlark,
	"module.bazel":      langStarlark,
	"tiltfile":          langStarlark,
	".bashrc":           langShell,
	".bash_profile":     langShell,
	".zshrc":            langShell,
	".profile":          langShell,
	"pkgbuild":          langShell,
}

var ignoredLangDirs = map[string]bool{
	"vendor":           true,
	"node_modules":     true,
	"bower_components": true,
	"third_party":      true,
	"third-party":      true,
	"extern":           true,
	"external":         true,
	"deps":             true,
	".yarn":            true,
	".pnp":             true,
	"__pycache__":      true,
	"venv":             true,
	".venv":            true,
}

var ignoredLangSuffixes = []string{
	".min.js",
	".min.css",
	".bundle.js",
	".pb.go",
	"_pb2.py",
	"_pb2_grpc.py",
	".gen.go",
	".g.dart",
	".designer.cs",
}

// ClassifyFile maps a repository-relative path to its programming language and
// hex color, returning ok=false for vendored, generated, data, or unknown files.
func ClassifyFile(filePath string) (name, color string, ok bool) {
	if filePath == "" {
		return "", "", false
	}
	parts := strings.Split(filePath, "/")
	for _, seg := range parts[:len(parts)-1] {
		if ignoredLangDirs[strings.ToLower(seg)] {
			return "", "", false
		}
	}
	base := parts[len(parts)-1]
	lower := strings.ToLower(base)
	for _, suf := range ignoredLangSuffixes {
		if strings.HasSuffix(lower, suf) {
			return "", "", false
		}
	}
	if strings.Contains(lower, ".generated.") {
		return "", "", false
	}
	if def, found := langByFilename[lower]; found {
		return def.name, def.color, true
	}
	if strings.HasPrefix(lower, "dockerfile.") || strings.HasPrefix(lower, "containerfile.") {
		return langDockerfile.name, langDockerfile.color, true
	}
	ext := strings.ToLower(path.Ext(base))
	if def, found := langByExt[ext]; found {
		return def.name, def.color, true
	}
	return "", "", false
}

// ComputeLanguages aggregates byte totals and percentages for recognized
// programming languages, sorted descending by byte count.
func ComputeLanguages(files []gitx.FileSize) []LanguageStat {
	totals := map[string]int64{}
	colors := map[string]string{}
	var sum int64
	for _, f := range files {
		if f.Size <= 0 {
			continue
		}
		name, color, ok := ClassifyFile(f.Path)
		if !ok {
			continue
		}
		totals[name] += f.Size
		colors[name] = color
		sum += f.Size
	}
	if sum == 0 {
		return nil
	}
	out := make([]LanguageStat, 0, len(totals))
	for name, n := range totals {
		pct := math.Round(float64(n)*1000/float64(sum)) / 10
		out = append(out, LanguageStat{
			Name:    name,
			Bytes:   n,
			Percent: pct,
			Color:   colors[name],
		})
	}
	slices.SortFunc(out, func(a, b LanguageStat) int {
		if c := cmp.Compare(b.Bytes, a.Bytes); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// SummarizeLanguages keeps up to maxNamed languages and folds any remaining
// tail into a single "Other" bucket for compact UI presentation.
func SummarizeLanguages(stats []LanguageStat, maxNamed int) []LanguageStat {
	if len(stats) == 0 || maxNamed <= 0 || len(stats) <= maxNamed {
		return slices.Clone(stats)
	}
	var total int64
	for _, s := range stats {
		total += s.Bytes
	}
	if total == 0 {
		return nil
	}
	out := make([]LanguageStat, 0, maxNamed+1)
	var otherBytes int64
	for i, s := range stats {
		if i < maxNamed {
			out = append(out, s)
		} else {
			otherBytes += s.Bytes
		}
	}
	if otherBytes > 0 {
		out = append(out, LanguageStat{
			Name:    "Other",
			Bytes:   otherBytes,
			Percent: math.Round(float64(otherBytes)*1000/float64(total)) / 10,
			Color:   otherLangColor,
		})
	}
	return out
}

type langCacheKey struct {
	repoID int64
	sha    string
}

type langCache struct {
	mu    sync.Mutex
	items map[langCacheKey][]LanguageStat
	order []langCacheKey
}

func (c *langCache) get(k langCacheKey) ([]LanguageStat, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		return nil, false
	}
	v, ok := c.items[k]
	if !ok {
		return nil, false
	}
	return slices.Clone(v), true
}

func (c *langCache) put(k langCacheKey, v []LanguageStat) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[langCacheKey][]LanguageStat, 32)
	}
	if _, exists := c.items[k]; exists {
		c.items[k] = slices.Clone(v)
		return
	}
	if len(c.order) >= maxLangCacheSize {
		evict := c.order[0]
		c.order = c.order[1:]
		delete(c.items, evict)
	}
	c.items[k] = slices.Clone(v)
	c.order = append(c.order, k)
}

func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// RepoLanguages returns the programming language breakdown of r at ref
// (defaulting to r.DefaultBranch). Results are cached per immutable commit SHA.
func (f *Forge) RepoLanguages(ctx context.Context, actor *store.User, r *store.Repo, ref string) ([]LanguageStat, error) {
	if r == nil {
		return nil, ErrNotFound
	}
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	if ref == "" {
		ref = r.DefaultBranch
	}
	if isFullSHA(ref) {
		if cached, ok := f.langs.get(langCacheKey{repoID: r.ID, sha: ref}); ok {
			return cached, nil
		}
	}
	g := f.Git(r)
	sha, err := g.ResolveRef(ctx, ref)
	if err != nil {
		if errors.Is(err, gitx.ErrNotFound) || g.IsEmpty(ctx) {
			return nil, nil
		}
		return nil, err
	}
	key := langCacheKey{repoID: r.ID, sha: sha}
	if cached, ok := f.langs.get(key); ok {
		return cached, nil
	}
	files, err := g.ListFileSizes(ctx, sha, maxLanguageFiles)
	if err != nil {
		if errors.Is(err, gitx.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	stats := ComputeLanguages(files)
	f.langs.put(key, stats)
	return stats, nil
}

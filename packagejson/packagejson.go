/*
Copyright © 2026 Benny Powers <web@bennypowers.com>

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program. If not, see <http://www.gnu.org/licenses/>.
*/
// Package packagejson provides parsing and export resolution for package.json files.
package packagejson

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"bennypowers.dev/mappa/fs"
)

// workspacesObjectFormat represents the object format for workspaces field.
// Used by yarn classic with nohoist: {"packages": [...], "nohoist": [...]}
type workspacesObjectFormat struct {
	Packages []string `json:"packages"`
}

// ErrNotExported is returned when a subpath is not exported by the package.
var ErrNotExported = errors.New("not exported by package.json")

// DefaultConditions is the default export condition priority for browser environments.
var DefaultConditions = []string{"browser", "import", "default"}

// ResolveOptions configures how conditional exports are resolved.
type ResolveOptions struct {
	// Conditions is the ordered list of conditions to try when resolving exports.
	// If nil, defaults to DefaultConditions.
	Conditions []string
}

// PackageJSON represents the subset of package.json relevant for import maps.
type PackageJSON struct {
	// Name is the package name (e.g., "lit", "@scope/pkg").
	Name string `json:"name"`
	// Version is the package version (e.g., "1.0.0").
	Version string `json:"version"`
	// Main is the legacy main entry point (e.g., "index.js").
	Main string `json:"main,omitempty"`
	// Module is the ESM entry point (e.g., "dist/index.mjs").
	Module string `json:"module,omitempty"`
	// Exports defines the package's export map. Can be a string, map, or array.
	Exports any `json:"exports,omitempty"`
	// Imports defines the package's import map for internal subpath imports.
	Imports any `json:"imports,omitempty"`
	// Dependencies maps package names to version specifiers.
	Dependencies map[string]string `json:"dependencies,omitempty"`
	// DevDependencies maps dev package names to version specifiers.
	DevDependencies map[string]string `json:"devDependencies,omitempty"`
	// PeerDependencies maps peer package names to version specifiers.
	PeerDependencies map[string]string `json:"peerDependencies,omitempty"`
	// OptionalDependencies maps optional package names to version specifiers.
	OptionalDependencies map[string]string `json:"optionalDependencies,omitempty"`
	// RawWorkspaces holds the raw JSON for the workspaces field.
	// Use WorkspacePatterns() to extract the patterns.
	RawWorkspaces json.RawMessage `json:"workspaces,omitempty"`
}

// WorkspacePatterns returns the workspace glob patterns from the workspaces field.
// Handles both array format ["packages/*"] and object format {"packages": ["libs/*"]}.
func (pkg *PackageJSON) WorkspacePatterns() []string {
	if len(pkg.RawWorkspaces) == 0 {
		return nil
	}

	// Try array format first (most common)
	var patterns []string
	if err := json.Unmarshal(pkg.RawWorkspaces, &patterns); err == nil {
		return patterns
	}

	// Try object format with "packages" key (yarn classic with nohoist)
	var obj workspacesObjectFormat
	if err := json.Unmarshal(pkg.RawWorkspaces, &obj); err == nil {
		return obj.Packages
	}

	return nil
}

// HasWorkspaces returns true if the package has workspace patterns defined.
func (pkg *PackageJSON) HasWorkspaces() bool {
	return len(pkg.WorkspacePatterns()) > 0
}

// ExportEntry represents a single export from a package.
type ExportEntry struct {
	Subpath string // The export subpath (e.g., ".", "./button")
	Target  string // The resolved target path (e.g., "index.js")
}

// WildcardExport represents a wildcard export pattern.
type WildcardExport struct {
	Pattern      string // The pattern (e.g., "./*")
	Target       string // The target prefix (e.g., "dist/")
	TargetSuffix string // The target suffix after * (e.g., ".js"), empty for pure folder wildcards
}

// Parse parses package.json data.
func Parse(data []byte) (*PackageJSON, error) {
	var pkg *PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, err
	}
	if pkg == nil {
		return nil, errors.New("package.json must be a JSON object")
	}
	return pkg, nil
}

// MaxPackageJSONSize caps manifest reads so an untrusted package.json cannot
// exhaust memory. Manifests larger than this are rejected rather than parsed.
// Fetched manifests should be checked against this limit before parsing too.
const MaxPackageJSONSize = 10 << 20 // 10 MiB

// ParseFile parses a package.json file.
func ParseFile(fs fs.FileSystem, path string) (*PackageJSON, error) {
	if info, err := fs.Stat(path); err == nil && info.Size() > MaxPackageJSONSize {
		return nil, fmt.Errorf("package.json %s exceeds maximum size (%d bytes)", path, MaxPackageJSONSize)
	}
	data, err := fs.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPackageJSONSize {
		return nil, fmt.Errorf("package.json %s exceeds maximum size (%d bytes)", path, MaxPackageJSONSize)
	}
	return Parse(data)
}

// BareEntry returns the package's default entry point, preferring the ESM
// "module" field, then the legacy "main" field, and finally index.js, matching
// Node's resolution when no "exports" field is present.
func (pkg *PackageJSON) BareEntry() string {
	if pkg.Module != "" {
		return trimDotSlash(pkg.Module)
	}
	if pkg.Main != "" {
		return trimDotSlash(pkg.Main)
	}
	return "index.js"
}

// exportsObject normalizes the "exports" field into a subpath map.
// A top-level array is sugar for {".": array}; a string is sugar for
// {".": "..."}. Returns false when exports is absent or has an invalid shape.
func (pkg *PackageJSON) exportsObject() (map[string]any, bool) {
	switch v := pkg.Exports.(type) {
	case map[string]any:
		return v, true
	case []any:
		return map[string]any{".": v}, true
	case string:
		return map[string]any{".": v}, true
	default:
		return nil, false
	}
}

// ImportMapEntry represents a single key-path pair for building import maps.
type ImportMapEntry struct {
	Key  string // Import key relative to package name (e.g., "", "/", "/utils")
	Path string // Target path relative to package root (e.g., "index.js", "dist/")
}

// ImportMapEntries returns the entries needed for a full import map: explicit
// exports, representable wildcard trailing-slash keys, and a plain
// trailing-slash fallback for packages with no exports. The caller maps each
// entry's Path to a URL.
//
// Wildcard exports whose pattern or target carries a suffix cannot be
// expressed as trailing-slash keys and are deliberately omitted here. Exact
// entries for those specifiers are emitted only by ResolveSpecifiers (used by
// trace and inject); full Resolve/generate defers them, since emitting a
// trailing-slash key would send the browser to the wrong target.
//
// Key conventions:
//   - "" means the bare package specifier (e.g., "lit")
//   - "/" means a trailing-slash key (e.g., "lit/")
//   - "/sub" means a subpath key (e.g., "lit/sub")
func (pkg *PackageJSON) ImportMapEntries(opts *ResolveOptions) []ImportMapEntry {
	var result []ImportMapEntry

	// With no exports field, Node falls back to module, then main, then index.js.
	if pkg.Exports == nil {
		result = append(result, ImportMapEntry{Key: "", Path: pkg.BareEntry()})
		if pkg.HasTrailingSlashExport(opts) {
			result = append(result, ImportMapEntry{Key: "/", Path: ""})
		}
		return result
	}

	entries := pkg.ExportEntries(opts)
	for _, entry := range entries {
		var key string
		if entry.Subpath == "." {
			key = ""
		} else {
			key = "/" + trimDotSlash(entry.Subpath)
		}
		result = append(result, ImportMapEntry{Key: key, Path: entry.Target})
	}

	wildcards := pkg.WildcardExports(opts)
	for _, w := range wildcards {
		if !trailingSlashEligibleWildcard(w) {
			continue
		}
		patternPrefix := strings.TrimSuffix(trimDotSlash(w.Pattern), "*")
		result = append(result, ImportMapEntry{
			Key:  "/" + patternPrefix,
			Path: w.Target,
		})
	}

	if len(wildcards) == 0 && pkg.HasTrailingSlashExport(opts) {
		result = append(result, ImportMapEntry{Key: "/", Path: ""})
	}

	return result
}

// ErrNotImported is returned when a subpath import is not defined in the package.
var ErrNotImported = errors.New("not defined in package.json imports")

// ResolveImport resolves a subpath import (e.g., "#internal") to its target.
// Subpath imports are defined in the "imports" field of package.json and allow
// packages to create internal aliases starting with #.
// Pass nil for opts to use DefaultConditions.
func (pkg *PackageJSON) ResolveImport(specifier string, opts *ResolveOptions) (string, error) {
	if pkg.Imports == nil {
		return "", ErrNotImported
	}

	importsMap, ok := pkg.Imports.(map[string]any)
	if !ok {
		return "", ErrNotImported
	}

	// Direct match
	if value, ok := importsMap[specifier]; ok {
		return resolveExportValueWithOpts(value, opts)
	}

	// Try wildcard pattern matching
	var patterns []string
	for pattern := range importsMap {
		if strings.Contains(pattern, "*") {
			patterns = append(patterns, pattern)
		}
	}
	sort.Slice(patterns, func(i, j int) bool {
		return len(patterns[i]) > len(patterns[j])
	})

	for _, pattern := range patterns {
		value := importsMap[pattern]
		matched, captured := matchExportPattern(pattern, specifier)
		if !matched {
			continue
		}
		target, err := resolveExportValueWithOpts(value, opts)
		if err != nil {
			return "", err
		}
		if strings.Contains(target, "*") {
			return strings.Replace(target, "*", captured, 1), nil
		}
		return target, nil
	}

	return "", ErrNotImported
}

// ResolveExport resolves a subpath export to its target file path.
// The subpath should be "." for the main export or "./subpath" for subpath exports.
// Returns the resolved path without leading "./".
// Pass nil for opts to use DefaultConditions.
//
// When the package has no "exports" field, "." resolves through BareEntry
// (module, then main, then index.js) and any other subpath returns
// ErrNotExported. Callers that receive ErrNotExported for a bare specifier may
// fall back to BareEntry themselves.
func (pkg *PackageJSON) ResolveExport(subpath string, opts *ResolveOptions) (string, error) {
	if pkg.Exports == nil {
		if subpath == "." {
			return pkg.BareEntry(), nil
		}
		return "", ErrNotExported
	}

	// Handle string export (simple case)
	if exportStr, ok := pkg.Exports.(string); ok {
		if subpath == "." {
			return trimDotSlash(exportStr), nil
		}
		return "", ErrNotExported
	}

	// Handle exports map, including top-level array sugar ({".": value}).
	exportsMap, ok := pkg.exportsObject()
	if !ok {
		return "", ErrNotExported
	}

	// Check if this is a condition-only export (no subpaths)
	hasSubpaths := false
	for key := range exportsMap {
		if strings.HasPrefix(key, ".") {
			hasSubpaths = true
			break
		}
	}

	if !hasSubpaths {
		// This is a condition-only export for the main entry
		if subpath == "." {
			return resolveConditionsWithOpts(exportsMap, opts)
		}
		return "", ErrNotExported
	}

	// Look up the subpath directly first
	exportValue, ok := exportsMap[subpath]
	if ok {
		return resolveExportValueWithOpts(exportValue, opts)
	}

	// Try wildcard pattern matching (e.g., "./*" -> "./elements/*")
	// Collect and sort patterns by specificity (longer prefix = higher priority)
	var patterns []string
	for pattern := range exportsMap {
		if strings.Contains(pattern, "*") {
			patterns = append(patterns, pattern)
		}
	}
	// Sort by length descending (more specific patterns first)
	sort.Slice(patterns, func(i, j int) bool {
		return len(patterns[i]) > len(patterns[j])
	})

	for _, pattern := range patterns {
		value := exportsMap[pattern]
		// Match pattern like "./*" or "./*.js"
		matched, captured := matchExportPattern(pattern, subpath)
		if !matched {
			continue
		}

		// Resolve the target value; null targets block the subpath
		target, err := resolveExportValueWithOpts(value, opts)
		if err != nil {
			return "", err
		}

		// Replace * in target with captured portion
		if strings.Contains(target, "*") {
			return strings.Replace(target, "*", captured, 1), nil
		}
		return target, nil
	}

	return "", ErrNotExported
}

// ExportEntries returns all non-wildcard export entries from the package.
// Pass nil for opts to use DefaultConditions.
func (pkg *PackageJSON) ExportEntries(opts *ResolveOptions) []ExportEntry {
	var entries []ExportEntry

	if pkg.Exports == nil {
		entries = append(entries, ExportEntry{
			Subpath: ".",
			Target:  pkg.BareEntry(),
		})
		return entries
	}

	// Handle string export
	if exportStr, ok := pkg.Exports.(string); ok {
		entries = append(entries, ExportEntry{
			Subpath: ".",
			Target:  trimDotSlash(exportStr),
		})
		return entries
	}

	// Handle exports map, including top-level array sugar ({".": value}).
	exportsMap, ok := pkg.exportsObject()
	if !ok {
		return entries
	}

	// Check if this is a condition-only export
	hasSubpaths := false
	for key := range exportsMap {
		if strings.HasPrefix(key, ".") {
			hasSubpaths = true
			break
		}
	}

	if !hasSubpaths {
		// Condition-only export for main entry
		if resolved, err := resolveConditionsWithOpts(exportsMap, opts); err == nil {
			entries = append(entries, ExportEntry{
				Subpath: ".",
				Target:  resolved,
			})
		}
		return entries
	}

	// Process each subpath
	for subpath, exportValue := range exportsMap {
		// Skip wildcards
		if strings.Contains(subpath, "*") {
			continue
		}

		resolved, err := resolveExportValueWithOpts(exportValue, opts)
		if err != nil {
			continue
		}

		entries = append(entries, ExportEntry{
			Subpath: subpath,
			Target:  resolved,
		})
	}

	return entries
}

// WildcardExports returns all wildcard export patterns from the package.
// Pass nil for opts to use DefaultConditions.
func (pkg *PackageJSON) WildcardExports(opts *ResolveOptions) []WildcardExport {
	var wildcards []WildcardExport

	exportsMap, ok := pkg.exportsObject()
	if !ok {
		return wildcards
	}

	for pattern, targetValue := range exportsMap {
		if !strings.Contains(pattern, "*") {
			continue
		}

		// Resolve the target value (handles strings, conditions, and arrays)
		targetStr := resolveWildcardTargetWithOpts(targetValue, opts)
		if targetStr == "" || !strings.Contains(targetStr, "*") {
			continue
		}

		// Extract the prefix and suffix around the wildcard
		target := trimDotSlash(targetStr)
		targetPrefix, targetSuffix, _ := strings.Cut(target, "*")

		wildcards = append(wildcards, WildcardExport{
			Pattern:      pattern,
			Target:       targetPrefix,
			TargetSuffix: targetSuffix,
		})
	}

	return wildcards
}

// resolveWildcardTargetWithOpts resolves a wildcard export value with custom conditions.
// Handles plain strings, conditional exports (maps), and fallback arrays.
func resolveWildcardTargetWithOpts(value any, opts *ResolveOptions) string {
	switch v := value.(type) {
	case string:
		return v
	case map[string]any:
		// Conditional export - try to resolve using configured conditions
		if result, err := resolveConditionsWithOpts(v, opts); err == nil {
			return result
		}
	case []any:
		// Fallback array - return first valid wildcard target
		for _, item := range v {
			if result := resolveWildcardTargetWithOpts(item, opts); result != "" {
				return result
			}
		}
	}
	return ""
}

// HasTrailingSlashExport returns true if the package should have a trailing slash import.
// Pass nil for opts to use DefaultConditions.
func (pkg *PackageJSON) HasTrailingSlashExport(opts *ResolveOptions) bool {
	if pkg.Exports == nil {
		return true
	}
	for _, w := range pkg.WildcardExports(opts) {
		if trailingSlashEligibleWildcard(w) {
			return true
		}
	}
	return false
}

// trailingSlashEligibleWildcard reports whether a wildcard export can be
// expressed as a trailing-slash import map key. A wildcard whose pattern has a
// suffix (e.g. "./*.js") or whose target has a suffix (e.g. "./*" ->
// "./dist/*.js") cannot: the browser would request a different specifier than
// the pattern describes. Exact entries for those specifiers are emitted only
// by ResolveSpecifiers (trace/inject); full Resolve/generate defers them.
func trailingSlashEligibleWildcard(w WildcardExport) bool {
	_, patternSuffix, _ := strings.Cut(w.Pattern, "*")
	return patternSuffix == "" && w.TargetSuffix == ""
}

// resolveExportValueWithOpts resolves an export value with custom conditions.
func resolveExportValueWithOpts(value any, opts *ResolveOptions) (string, error) {
	if value == nil {
		return "", ErrNotExported
	}
	switch v := value.(type) {
	case string:
		return trimDotSlash(v), nil
	case map[string]any:
		return resolveConditionsWithOpts(v, opts)
	case []any:
		for _, item := range v {
			if result, err := resolveExportValueWithOpts(item, opts); err == nil {
				return result, nil
			}
		}
		return "", ErrNotExported
	}
	return "", ErrNotExported
}

// resolveConditionsWithOpts resolves a conditional export map to a path.
// Tries each condition in opts.Conditions order, recursing into nested maps.
func resolveConditionsWithOpts(conditions map[string]any, opts *ResolveOptions) (string, error) {
	conditionList := DefaultConditions
	if opts != nil && len(opts.Conditions) > 0 {
		conditionList = opts.Conditions
	}

	for _, cond := range conditionList {
		if value, ok := conditions[cond]; ok {
			if value == nil {
				return "", ErrNotExported
			}
			switch v := value.(type) {
			case map[string]any:
				if result, err := resolveConditionsWithOpts(v, opts); err == nil {
					return result, nil
				}
			case string:
				return trimDotSlash(v), nil
			case []any:
				if result, err := resolveExportValueWithOpts(v, opts); err == nil {
					return result, nil
				}
			}
		}
	}

	return "", ErrNotExported
}

// trimDotSlash removes a leading "./" from a path.
func trimDotSlash(path string) string {
	return strings.TrimPrefix(path, "./")
}

// matchExportPattern matches a subpath against an export pattern with wildcards.
// Pattern examples: "./*", "./*.js", "./lib/*"
// Returns (matched, captured) where captured is the portion matching *.
func matchExportPattern(pattern, subpath string) (bool, string) {
	prefix, suffix, found := strings.Cut(pattern, "*")
	if !found {
		return false, ""
	}

	// Check if subpath matches the prefix and suffix
	if !strings.HasPrefix(subpath, prefix) {
		return false, ""
	}

	remaining := subpath[len(prefix):]

	if suffix == "" {
		// Pattern like "./*" - capture everything after prefix
		return true, remaining
	}

	// Pattern like "./*.js" - suffix must match
	if !strings.HasSuffix(remaining, suffix) {
		return false, ""
	}

	// Capture is the part between prefix and suffix
	captured := remaining[:len(remaining)-len(suffix)]
	return true, captured
}

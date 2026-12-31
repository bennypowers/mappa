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

// Package inject provides the inject command for mappa.
package inject

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"bennypowers.dev/mappa/fs"
	"bennypowers.dev/mappa/inject"
	"bennypowers.dev/mappa/internal/output"
)

// Cmd is the inject cobra command that traces HTML files and updates
// their import map script tags in-place with per-file minimal import maps.
var Cmd = &cobra.Command{
	Use:   "inject",
	Short: "Trace HTML files and inject import maps in-place",
	Long: `Trace HTML files and update their import map script tags in-place.

For each file, traces module imports to generate a minimal import map,
merges with any existing manual imports (traced imports take precedence),
and writes the result back to the file.`,
	Example: `  # Inject import maps into all HTML files
  mappa inject --glob "_site/**/*.html"

  # Custom URL template
  mappa inject --glob "_site/**/*.html" --template "/assets/packages/{package}/{path}"

  # Parallel processing with custom worker count
  mappa inject --glob "_site/**/*.html" -j 8

  # Dry run to see what would change
  mappa inject --glob "_site/**/*.html" --dry-run`,
	SilenceUsage: true,
	RunE:         run,
}

func init() {
	Cmd.Flags().String("glob", "", "Glob pattern to match HTML files (required)")
	_ = Cmd.MarkFlagRequired("glob")
	Cmd.Flags().String("template", "", "URL template (default: /node_modules/{package}/{path})")
	Cmd.Flags().StringSlice("conditions", nil, "Export condition priority (e.g., production,browser,import,default)")
	Cmd.Flags().IntP("jobs", "j", 0, "Number of parallel workers (default: number of CPUs)")
	Cmd.Flags().Bool("dry-run", false, "Show what would change without modifying files")
	Cmd.Flags().StringP("format", "f", "text", "Output format (text, json)")
}

func run(cmd *cobra.Command, args []string) error {
	osfs := fs.NewOSFileSystem()

	absRoot, err := filepath.Abs(viper.GetString("package"))
	if err != nil {
		return fmt.Errorf("invalid package directory: %w", err)
	}

	// Collect files from glob pattern
	globPattern, _ := cmd.Flags().GetString("glob")

	matches, err := doublestar.FilepathGlob(globPattern)
	if err != nil {
		return fmt.Errorf("invalid glob pattern: %w", err)
	}

	if len(matches) == 0 {
		return fmt.Errorf("no files matched the glob pattern %q", globPattern)
	}

	// Deduplicate by absolute path
	seen := make(map[string]struct{})
	var files []string
	for _, match := range matches {
		absPath, err := filepath.Abs(match)
		if err != nil {
			return fmt.Errorf("invalid file path %q: %w", match, err)
		}
		if _, exists := seen[absPath]; !exists {
			seen[absPath] = struct{}{}
			files = append(files, absPath)
		}
	}

	// Get flags
	templateArg, _ := cmd.Flags().GetString("template")
	conditions, _ := cmd.Flags().GetStringSlice("conditions")
	parallel, _ := cmd.Flags().GetInt("jobs")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	format, _ := cmd.Flags().GetString("format")
	if format != "text" && format != "json" {
		return fmt.Errorf("invalid format %q: must be 'text' or 'json'", format)
	}

	// Collect JSON warnings for the summary and stream text warnings as they occur.
	var warningOutput io.Writer
	if format == "text" {
		warningOutput = cmd.ErrOrStderr()
	}
	logger := output.NewWarningLogger(warningOutput)
	opts := inject.Options{
		Template:   templateArg,
		Conditions: conditions,
		Parallel:   parallel,
		DryRun:     dryRun,
		Logger:     logger,
	}

	// Run inject
	start := time.Now()
	results := inject.InjectBatch(osfs, files, absRoot, opts)

	// Collect results
	var stats inject.Stats
	stats.Total = len(files)

	// Keep text output streaming. Only JSON records depend on file order.
	var records []inject.Result
	for result := range results {
		if result.Error != "" {
			stats.Errors++
			if format == "json" {
				records = append(records, result)
			} else {
				fmt.Fprintf(os.Stderr, "Error: %s: %s\n", result.File, result.Error)
			}
		} else if result.Modified {
			if result.Inserted {
				stats.Inserted++
			} else {
				stats.Updated++
			}
			if format == "json" {
				records = append(records, result)
			} else {
				action := "updated"
				if dryRun {
					action = "would update"
				}
				if result.Inserted {
					action = "inserted into"
					if dryRun {
						action = "would insert into"
					}
				}
				fmt.Printf("%s %s\n", action, result.File)
			}
		} else {
			stats.Skipped++
		}
	}
	stats.Duration = time.Since(start).Milliseconds()

	// Output summary
	if format == "text" {
		if dryRun {
			fmt.Printf("\nDry run: %d files would be modified (%d updated, %d new), %d unchanged, %d errors\n",
				stats.Updated+stats.Inserted, stats.Updated, stats.Inserted, stats.Skipped, stats.Errors)
		} else {
			fmt.Printf("Injected: %d files modified (%d updated, %d new), %d unchanged, %d errors\n",
				stats.Updated+stats.Inserted, stats.Updated, stats.Inserted, stats.Skipped, stats.Errors)
		}
	} else {
		sort.Slice(records, func(i, j int) bool { return records[i].File < records[j].File })
		encoder := json.NewEncoder(cmd.OutOrStdout())
		for _, result := range records {
			if err := encoder.Encode(result); err != nil {
				return fmt.Errorf("encoding result for %s: %w", result.File, err)
			}
		}
		warnings := logger.Warnings()
		slices.Sort(warnings)
		summary := struct {
			inject.Stats
			Warnings []string `json:"warnings,omitempty"`
		}{stats, slices.Compact(warnings)}
		if err := json.NewEncoder(cmd.ErrOrStderr()).Encode(summary); err != nil {
			return fmt.Errorf("encoding inject stats: %w", err)
		}
	}

	if stats.Errors > 0 {
		// Each failed file already has a diagnostic on stdout. Keep Cobra
		// from appending a plain-text error to the JSON summary.
		if format == "json" {
			cmd.SilenceErrors = true
		}
		return fmt.Errorf("%d of %d files failed", stats.Errors, stats.Total)
	}

	return nil
}

// Copyright (c) 2020, 2022-2026 D. Bohdan
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/alecthomas/kong"
	"github.com/shirou/gopsutil/v4/process"
)

const (
	exitError    = 1
	exitBadUsage = 2

	filePerms = 0o644

	defaultDumpPath   = ""
	defaultLength     = 20
	defaultMemFormat  = "%.1f"
	defaultNewlines   = false
	defaultOutputPath = "-"
	defaultQuiet      = false
	defaultRecordTime = 1000 // ms
	defaultSampleTime = 200  // ms
	defaultTimeFormat = "%d:%02d:%04.1f"
	defaultVerbose    = false
	defaultWait       = -1

	millisInNanosecond  = 1_000_000
	sparklineLowMaximum = 10_000
	usageDivisor        = 1 << 20 // Report memory usage in binary megabytes.

	version = "0.11.0"
)

var sparklineTicks = []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}

type signalError struct {
	signal os.Signal
}

func (e signalError) Error() string {
	return fmt.Sprintf("received signal: %v", e.signal)
}

func (e signalError) Is(target error) bool {
	_, ok := target.(signalError)

	return ok
}

type config struct {
	arguments  []string
	command    string
	dumpPath   string
	length     int
	memFormat  string
	newlines   bool
	outputPath string
	quiet      bool
	record     int
	sample     int
	timeFormat string
	wait       int
}

// CLI is the command-line interface definition parsed by Kong. The command
// and its arguments are split off before parsing (see splitArgs), so they are
// only declared here to document them in the usage message.
type CLI struct {
	Command   string   `arg:"" help:"Command to run."           name:"command" optional:""`
	Arguments []string `arg:"" help:"Arguments to the command." name:"arg"     optional:""`

	DumpPath   string           `help:"File to append full memory usage history to when finished"                      long:"dump"                                               name:"dump"        placeholder:"path" short:"d"`
	Length     int              `default:"${default_length}"                                                           help:"Sparkline length"                                   long:"length"      placeholder:"n"    short:"l"`
	MemFormat  string           `default:"${default_mem_format}"                                                       help:"Format string for memory amounts"                   long:"mem-format"  placeholder:"fmt"  short:"m"`
	Newlines   bool             `help:"Print new sparkline on new line instead of over previous"                       long:"newlines"                                           short:"n"`
	OutputPath string           `default:"${default_output_path}"                                                      help:"Output file to append to ('-' for standard error)"  long:"output"      name:"output"      placeholder:"path" short:"o"`
	Quiet      bool             `help:"Do not print sparklines, only final report"                                     long:"quiet"                                              short:"q"`
	Record     int              `default:"${default_record_time}"                                                      help:"How frequently to record/report memory usage in ms" long:"record"      placeholder:"ms"   short:"r"`
	Sample     int              `default:"${default_sample_time}"                                                      help:"How frequently to sample memory usage in ms"        long:"sample"      placeholder:"ms"   short:"s"`
	TimeFormat string           `default:"${default_time_format}"                                                      help:"Format string for run time"                         long:"time-format" placeholder:"fmt"  short:"t"`
	Version    kong.VersionFlag `help:"Print the version number and exit"                                              long:"version"                                            short:"V"`
	Wait       int              `help:"Set '--sample' and '--record' time simultaneously (that both options override)" long:"wait"                                               placeholder:"ms"   short:"w"`
}

// Help returns the long help message printed by --help.
func (CLI) Help() string {
	return `Samples are taken every 200 ms and a record is printed every 1000 ms.
Use --wait to set both times at once.`
}

type MemoryTracker struct {
	timestamps []int64
	values     []uint64
	maximum    uint64
	mu         sync.RWMutex
}

func (mt *MemoryTracker) AddRecord(timestamp int64, value uint64) {
	mt.mu.Lock()
	defer mt.mu.Unlock()

	mt.timestamps = append(mt.timestamps, timestamp)
	mt.values = append(mt.values, value)

	if value > mt.maximum {
		mt.maximum = value
	}
}

func (mt *MemoryTracker) History(count int) ([]int64, []uint64, uint64) {
	mt.mu.RLock()
	defer mt.mu.RUnlock()

	if count < 0 || count > len(mt.values) {
		count = len(mt.values)
	}

	timestampsCopy := make([]int64, count)
	copy(timestampsCopy, mt.timestamps[len(mt.timestamps)-count:])

	valuesCopy := make([]uint64, count)
	copy(valuesCopy, mt.values[len(mt.values)-count:])

	return timestampsCopy, valuesCopy, mt.maximum
}

// valueOptions are the memsparkline options that take a value. They are used
// to find where memsparkline's own options end and the command begins, so
// that a value such as "-w 2000" is not mistaken for the command.
var valueOptions = map[string]bool{
	"-d": true, "--dump": true,
	"-l": true, "--length": true,
	"-m": true, "--mem-format": true,
	"-o": true, "--output": true,
	"-r": true, "--record": true,
	"-s": true, "--sample": true,
	"-t": true, "--time-format": true,
	"-w": true, "--wait": true,
}

// splitArgs splits the command line into memsparkline's own arguments and
// the command to run with its arguments. Flag parsing stops at the first
// token that is neither an option nor the value of an option (or at the "--"
// end-of-options marker), so the command and everything after it are never
// interpreted as memsparkline's flags. A leading "--" is dropped, since it
// only separates the options from the command.
func splitArgs(args []string) ([]string, []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]

		if arg == "--" {
			// Drop the end-of-options marker and take the rest verbatim.
			return args[:i], args[i+1:]
		}

		if !strings.HasPrefix(arg, "-") {
			// The first non-option token starts the command.
			return args[:i], args[i:]
		}

		// Skip the value of an option that takes one, so that it is not
		// mistaken for the command.
		if valueOptions[arg] {
			i++
		}
	}

	return args, nil
}

// parseArgs parses the command line and returns the configuration.
// It prints help or the version and exits when requested, and exits with a
// usage error when the command line is invalid.
func parseArgs() config {
	var cli CLI

	parser, err := kong.New(&cli,
		kong.Name(filepath.Base(os.Args[0])),
		kong.Description("Track the RAM usage (resident set size) of a process and its descendants in real time."),
		kong.ValueFormatter(formatHelpValue),
		kong.Vars{
			"default_length":      strconv.Itoa(defaultLength),
			"default_mem_format":  defaultMemFormat,
			"default_output_path": defaultOutputPath,
			"default_record_time": strconv.Itoa(defaultRecordTime),
			"default_sample_time": strconv.Itoa(defaultSampleTime),
			"default_time_format": defaultTimeFormat,
			"version":             version,
		},
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(exitError)
	}

	// Only memsparkline's own options are parsed by Kong. The command and its
	// arguments are taken verbatim so that flags belonging to the command
	// (for example "-hf") are not mistaken for memsparkline's.
	optArgs, commandAndArgs := splitArgs(os.Args[1:])

	ctx, err := parser.Parse(optArgs)
	if err != nil {
		// Print a short usage message and the error to stderr, then exit.
		fmt.Fprintf(os.Stderr, "Usage: %s <command> [<arg> ...] [flags]\n", filepath.Base(os.Args[0]))
		fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
		os.Exit(exitBadUsage)
	}

	var command string
	var arguments []string

	if len(commandAndArgs) > 0 {
		command = commandAndArgs[0]
		arguments = commandAndArgs[1:]
	}

	if command == "" {
		// Print a usage message and exit, as the command is required.
		fmt.Fprintf(os.Stderr, "Usage: %s <command> [<arg> ...] [flags]\n", filepath.Base(os.Args[0]))
		fmt.Fprintf(os.Stderr, "\nError: command is required\n")
		os.Exit(exitBadUsage)
	}

	cfg := config{
		arguments:  arguments,
		command:    command,
		dumpPath:   cli.DumpPath,
		length:     cli.Length,
		memFormat:  cli.MemFormat,
		newlines:   cli.Newlines,
		outputPath: cli.OutputPath,
		quiet:      cli.Quiet,
		record:     cli.Record,
		sample:     cli.Sample,
		timeFormat: cli.TimeFormat,
		wait:       cli.Wait,
	}

	if cfg.arguments == nil {
		cfg.arguments = []string{}
	}

	// Handle the wait option.
	if flagSet(ctx, "wait") {
		if !flagSet(ctx, "record") {
			cfg.record = cfg.wait
		}

		if !flagSet(ctx, "sample") {
			cfg.sample = cfg.wait
		}
	}

	return cfg
}

// flagSet reports whether the named flag was given on the command line.
func flagSet(ctx *kong.Context, name string) bool {
	for _, path := range ctx.Path {
		if path.Flag != nil && path.Flag.Name == name && !path.Resolved {
			return true
		}
	}

	return false
}

// formatHelpValue formats a value's help text, appending its default value when it has one.
func formatHelpValue(value *kong.Value) string {
	help, _ := strings.CutSuffix(kong.DefaultHelpValueFormatter(value), ".")

	if !value.HasDefault || value.Default == "" {
		return help
	}

	help, hadClosingParen := strings.CutSuffix(help, ")")
	if hadClosingParen {
		help += ", "
	} else {
		help += " ("
	}

	defaultValue := value.Default
	if strings.ContainsFunc(defaultValue, func(r rune) bool {
		return !unicode.IsDigit(r)
	}) {
		defaultValue = fmt.Sprintf("'%s'", defaultValue)
	}

	return fmt.Sprintf("%sdefault: %s)", help, defaultValue)
}

func main() {
	cfg := parseArgs()

	if err := run(cfg); err != nil {
		if !cfg.newlines && cfg.outputPath == defaultOutputPath && errors.Is(err, signalError{}) {
			fmt.Fprintln(os.Stderr)
		}

		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.ExitCode())
		}

		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(exitError)
	}
}

func run(cfg config) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Set up signal handling.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	startTime := time.Now().UTC()

	// Prepare stderr or file output.
	output, err := getOutput(cfg.outputPath)
	if err != nil {
		return err
	}

	if output != os.Stderr {
		defer output.Close()
	}

	// We use '\r' to print the sparklines on the same line by default.
	coreFormat := "%s " + cfg.memFormat
	sparklineFormat := "\r" + coreFormat

	if cfg.newlines {
		sparklineFormat = coreFormat + "\n"
	}

	// Start the command.
	cmd := exec.CommandContext(ctx, cfg.command, cfg.arguments...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start command: %w", err)
	}

	// Ensure we shut down the process.
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	// Get the process.
	//nolint:gosec
	proc, err := process.NewProcess(int32(cmd.Process.Pid))
	if err != nil {
		return fmt.Errorf("failed to get process: %w", err)
	}

	// Create the memory-tracking data structures and closures that append to them.
	memTracker := &MemoryTracker{}
	sample := []uint64{}

	addSample := func() error {
		mem, err := getMemoryUsage(proc)
		if err != nil {
			return err
		}

		sample = append(sample, mem)

		return nil
	}

	addRecord := func() {
		if len(sample) == 0 {
			return
		}

		memTracker.AddRecord(time.Now().UnixNano(), slices.Max(sample))

		if !cfg.quiet {
			_, values, maximum := memTracker.History(cfg.length)
			line := sparkline(maximum, values)
			fmt.Fprintf(output, sparklineFormat, line, float64(maximum)/usageDivisor)
		}

		sample = []uint64{}
	}

	// Start memory tracking by adding an initial record before we wait.
	_ = addSample()

	addRecord()

	done := make(chan error, 1)

	go func() {
		sampleTicker := time.NewTicker(time.Duration(cfg.sample) * time.Millisecond)
		defer sampleTicker.Stop()

		recordTicker := time.NewTicker(time.Duration(cfg.record) * time.Millisecond)
		defer recordTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				return

			case <-sampleTicker.C:
				err := addSample()
				if err != nil {
					continue
				}

			case <-recordTicker.C:
				addRecord()
			}
		}
	}()

	go func() {
		done <- cmd.Wait()
	}()

	// Wait for either the command's completion or a signal.
	var doneErr error

	select {
	case err := <-done:
		// Stop memory tracking.
		cancel()

		doneErr = err

	case sig := <-sigChan:
		cancel()

		return signalError{signal: sig}
	}

	// Get the complete final stats.
	timestamps, values, maximum := memTracker.History(-1)
	endTime := time.Now().UTC()

	if len(values) == 0 {
		fmt.Fprintln(output, "no data collected")
	} else {
		if !cfg.newlines && !cfg.quiet {
			fmt.Fprintln(output)
		}

		summary := summarize(values, maximum, startTime, endTime, cfg.memFormat, cfg.timeFormat)
		fmt.Fprintln(output, summary)
	}

	// Dump the memory usage history if required.
	if cfg.dumpPath != defaultDumpPath {
		if err := dumpHistory(cfg.dumpPath, timestamps, values); err != nil {
			return fmt.Errorf("failed to dump history: %w", err)
		}
	}

	return doneErr
}

func getOutput(path string) (*os.File, error) {
	if path == defaultOutputPath {
		return os.Stderr, nil
	}

	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerms)
	if err != nil {
		return nil, fmt.Errorf("failed to open output file: %w", err)
	}

	return file, nil
}

func getMemoryUsage(proc *process.Process) (uint64, error) {
	queue := []*process.Process{proc}
	var total uint64

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		if current == nil {
			continue
		}

		mem, err := current.MemoryInfo()
		if err != nil {
			return 0, fmt.Errorf("failed to get process memory information: %w", err)
		}

		total += mem.RSS

		children, err := current.Children()
		if err != nil && !errors.Is(err, process.ErrorNoChildren) {
			return 0, fmt.Errorf("failed to list process children: %w", err)
		}

		queue = append(queue, children...)
	}

	return total, nil
}

func summarize(values []uint64, maximum uint64, start, end time.Time, memFormat, timeFormat string) string {
	avg := average(values)

	result := strings.Builder{}

	result.WriteString(" avg: ")
	fmt.Fprintf(&result, memFormat, float64(avg)/usageDivisor)
	result.WriteString("\n max: ")
	fmt.Fprintf(&result, memFormat, float64(maximum)/usageDivisor)
	result.WriteString("\ntime: ")

	hours, minutes, seconds := hmsDelta(start, end)

	fmt.Fprintf(&result, timeFormat, hours, minutes, seconds)

	return result.String()
}

func average[T uint64](values []T) uint64 {
	var sum uint64
	for _, value := range values {
		sum += uint64(value)
	}

	if len(values) == 0 {
		return 0
	}

	return sum / uint64(len(values))
}

func dumpHistory(path string, timestamps []int64, values []uint64) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerms)
	if err != nil {
		return err
	}
	defer file.Close()

	writer := bufio.NewWriter(file)

	for i, timestamp := range timestamps {
		_, err := fmt.Fprintf(writer, "%d %d\n", timestamp/millisInNanosecond, values[i])
		if err != nil {
			return fmt.Errorf("failed to write timestamp-value pair: %w", err)
		}
	}

	if err := writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush output buffer: %w", err)
	}

	return nil
}

//nolint:mnd
func hmsDelta(start, end time.Time) (int, int, float64) {
	delta := end.Sub(start)
	totalMillis := int(delta / time.Millisecond)

	hours := totalMillis / (60 * 60 * 1000)
	remaining := totalMillis % (60 * 60 * 1000)
	minutes := remaining / (60 * 1000)
	remaining %= 60 * 1000
	seconds := float64(remaining) / 1000.0

	return hours, minutes, seconds
}

func sparkline(maximum uint64, data []uint64) string {
	if maximum <= sparklineLowMaximum {
		return strings.Repeat(string(sparklineTicks[0]), max(1, len(data)))
	}

	tickMax := len(sparklineTicks) - 1
	result := strings.Builder{}

	for _, x := range data {
		//nolint:gosec
		tickIndex := int(uint64(tickMax) * x / maximum)

		result.WriteRune(sparklineTicks[tickIndex])
	}

	return result.String()
}

//gox:build profiling

// Package main provides optional runtime profiling for wireguard-go.
//
// Build with: go build -tags=profiling
//
// # Environment Variables
//
// Output Control:
//
//	WG_PROFILE_DIR        Output directory for profile files (default: current directory)
//	WG_PROFILE_PREFIX     Filename prefix (default: "wireguard-go"); PID is appended automatically
//
// Master Switch:
//
//	WG_PROFILE_ALL        Enable all profiles with sensible defaults: "1", "true", or "yes"
//
// Individual Profile Toggles:
//
//	WG_PROFILE_CPU        Enable CPU profiling: "1", "true", or "yes" (default: disabled)
//	WG_PROFILE_HEAP       Enable heap profiling: "1", "true", or "yes" (default: disabled)
//	WG_PROFILE_ALLOCS     Enable allocs profiling: "1", "true", or "yes" (default: follows HEAP)
//	WG_PROFILE_GOROUTINE  Enable goroutine profiling: "1", "true", or "yes" (default: disabled)
//	WG_PROFILE_THREADCREATE Enable threadcreate profiling: "1", "true", or "yes" (default: disabled)
//	WG_PROFILE_TRACE      Enable execution tracing: "1", "true", or "yes" (default: disabled)
//
// Profile Rates and Parameters:
//
//	WG_PROFILE_MUTEX_RATE    Mutex profiling fraction: 1/N events recorded, 0=disabled (default: 0)
//	                         Use 1 for all events, higher values for sampling
//	WG_PROFILE_BLOCK_RATE    Block profiling rate in nanoseconds: events >= N ns recorded (default: 0)
//	                         Use 1 for all events, higher values filter short blocks
//	WG_PROFILE_MEM_RATE      Memory profiling rate in bytes: allocation sampling (default: 524288/512KB)
//	                         Lower values = more granular but higher overhead
//	WG_PROFILE_GOROUTINE_DEBUG  Goroutine profile debug level: 0=binary, 1=text, 2=text+runtime frames (default: 0)
//
// Periodic Dumping:
//
//	WG_PROFILE_INTERVAL   Periodic dump interval (e.g., "30s", "5m", "1h") (default: disabled)
//	                      When set, profiles are written at this interval in addition to signals
//
// Signal Handling:
//
//	SIGUSR1  Write all profiles and continue (CPU profile restarts with timestamp suffix)
//	SIGUSR2  Write all profiles and continue (alias for SIGUSR1)
//	SIGINT   Write all profiles and exit
//	SIGTERM  Write all profiles and exit
//
// # Example Usage
//
// Enable all profiling with defaults:
//
//	WG_PROFILE_ALL=1 ./wireguard-go -f wg0
//
// Selective profiling with custom rates:
//
//	WG_PROFILE_CPU=1 WG_PROFILE_MUTEX_RATE=10 WG_PROFILE_BLOCK_RATE=1000 ./wireguard-go -f wg0
//
// Long-running test with periodic dumps:
//
//	WG_PROFILE_ALL=1 WG_PROFILE_INTERVAL=60s WG_PROFILE_DIR=/tmp/profiles ./wireguard-go -f wg0
//
// High-resolution memory profiling:
//
//	WG_PROFILE_HEAP=1 WG_PROFILE_MEM_RATE=1 ./wireguard-go -f wg0
//
// Dump profiles without stopping:
//
//	kill -USR1 $(pidof wireguard-go)
//
// # Analysis
//
//	go tool pprof wireguard-go.<pid>.cpu.pprof
//	go tool pprof -alloc_space wireguard-go.<pid>.heap.pprof
//	go tool pprof -contentions wireguard-go.<pid>.mutex.pprof
//	go tool trace wireguard-go.<pid>.trace
//
// # Output Files
//
// All files follow the pattern: <prefix>.<pid>[.<generation>].<type>.<ext>
//
//	wireguard-go.12345.cpu.pprof        - CPU profile
//	wireguard-go.12345.heap.pprof       - Heap profile (live objects)
//	wireguard-go.12345.allocs.pprof     - Allocations profile (cumulative)
//	wireguard-go.12345.goroutine.pprof  - Goroutine profile
//	wireguard-go.12345.mutex.pprof      - Mutex contention profile
//	wireguard-go.12345.block.pprof      - Block profile
//	wireguard-go.12345.threadcreate.pprof - Thread creation profile
//	wireguard-go.12345.trace            - Execution trace
package main

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Default values for profiling parameters.
const (
	defaultMemProfileRate = 524288 // 512KB - Go's default
	defaultMutexRate      = 1      // record all mutex events when enabled
	defaultBlockRate      = 1      // record all block events when enabled (in ns)
)

var (
	profMu       sync.Mutex
	profConfig   profilerConfig
	profState    profilerState
	profShutdown chan struct{}
)

type profilerConfig struct {
	// Output settings
	dir    string
	prefix string

	// Profile enables
	cpuEnabled          bool
	heapEnabled         bool
	allocsEnabled       bool
	goroutineEnabled    bool
	threadcreateEnabled bool
	traceEnabled        bool

	// Profile rates
	mutexRate      int // 1/N fraction for mutex profiling, 0=disabled
	blockRate      int // nanoseconds threshold for block profiling, 0=disabled
	memRate        int // bytes between samples for memory profiling
	goroutineDebug int // 0=binary, 1=text, 2=text with runtime frames

	// Periodic dumping
	interval time.Duration
}

type profilerState struct {
	basePrefix    string    // Base prefix without generation
	currentPrefix string    // Current prefix (may include generation for periodic dumps)
	cpuFile       *os.File  // Active CPU profile file
	traceFile     *os.File  // Active trace file
	generation    int       // Incremented on each dump for unique filenames
	startTime     time.Time // When profiling started
}

func init() {
	pid := os.Getpid()

	// Output settings
	profConfig.dir = envString("WG_PROFILE_DIR", ".")
	profConfig.prefix = envString("WG_PROFILE_PREFIX", "wireguard-go")
	profState.basePrefix = filepath.Join(profConfig.dir, fmt.Sprintf("%s.%d", profConfig.prefix, pid))
	profState.currentPrefix = profState.basePrefix
	profState.startTime = time.Now()

	// Check for "enable all" shortcut
	enableAll := envBool("WG_PROFILE_ALL")

	// Individual profile toggles
	profConfig.cpuEnabled = enableAll || envBool("WG_PROFILE_CPU")
	profConfig.heapEnabled = enableAll || envBool("WG_PROFILE_HEAP")
	profConfig.goroutineEnabled = enableAll || envBool("WG_PROFILE_GOROUTINE")
	profConfig.threadcreateEnabled = enableAll || envBool("WG_PROFILE_THREADCREATE")
	profConfig.traceEnabled = enableAll || envBool("WG_PROFILE_TRACE")

	// Allocs defaults to following heap, but can be independently controlled
	if envSet("WG_PROFILE_ALLOCS") {
		profConfig.allocsEnabled = envBool("WG_PROFILE_ALLOCS")
	} else {
		profConfig.allocsEnabled = profConfig.heapEnabled
	}

	// Profile rates
	if enableAll {
		profConfig.mutexRate = envInt("WG_PROFILE_MUTEX_RATE", defaultMutexRate)
		profConfig.blockRate = envInt("WG_PROFILE_BLOCK_RATE", defaultBlockRate)
	} else {
		profConfig.mutexRate = envInt("WG_PROFILE_MUTEX_RATE", 0)
		profConfig.blockRate = envInt("WG_PROFILE_BLOCK_RATE", 0)
	}

	profConfig.memRate = envInt("WG_PROFILE_MEM_RATE", defaultMemProfileRate)
	profConfig.goroutineDebug = envInt("WG_PROFILE_GOROUTINE_DEBUG", 0)

	// Periodic dump interval
	if intervalStr := os.Getenv("WG_PROFILE_INTERVAL"); intervalStr != "" {
		if d, err := time.ParseDuration(intervalStr); err == nil && d > 0 {
			profConfig.interval = d
		} else {
			logf("profiling: invalid WG_PROFILE_INTERVAL %q, ignoring", intervalStr)
		}
	}

	// Ensure output directory exists
	if err := os.MkdirAll(profConfig.dir, 0755); err != nil {
		logProfileError("create profile directory", err)
	}

	// Apply runtime settings
	runtime.MemProfileRate = profConfig.memRate

	if profConfig.mutexRate > 0 {
		runtime.SetMutexProfileFraction(profConfig.mutexRate)
	}

	if profConfig.blockRate > 0 {
		runtime.SetBlockProfileRate(profConfig.blockRate)
	}

	// Start continuous profiles
	if profConfig.cpuEnabled {
		if err := startCPUProfile(); err != nil {
			logProfileError("start CPU profile", err)
		}
	}

	if profConfig.traceEnabled {
		if err := startTrace(); err != nil {
			logProfileError("start trace", err)
		}
	}

	// Log configuration
	logProfileConfig()

	// Set up signal handler
	profShutdown = make(chan struct{})
	go handleProfileSignals()

	// Start periodic dumper if configured
	if profConfig.interval > 0 {
		go periodicDumper()
	}
}

func startCPUProfile() error {
	profMu.Lock()
	defer profMu.Unlock()

	if profState.cpuFile != nil {
		return nil
	}

	path := profState.currentPrefix + ".cpu.pprof"
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}

	if err := pprof.StartCPUProfile(f); err != nil {
		f.Close()
		os.Remove(path)
		return fmt.Errorf("start: %w", err)
	}

	profState.cpuFile = f
	return nil
}

func stopCPUProfile() {
	profMu.Lock()
	defer profMu.Unlock()

	if profState.cpuFile == nil {
		return
	}

	pprof.StopCPUProfile()
	profState.cpuFile.Close()
	profState.cpuFile = nil
}

func startTrace() error {
	profMu.Lock()
	defer profMu.Unlock()

	if profState.traceFile != nil {
		return nil
	}

	path := profState.currentPrefix + ".trace"
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}

	if err := trace.Start(f); err != nil {
		f.Close()
		os.Remove(path)
		return fmt.Errorf("start: %w", err)
	}

	profState.traceFile = f
	return nil
}

func stopTrace() {
	profMu.Lock()
	defer profMu.Unlock()

	if profState.traceFile == nil {
		return
	}

	trace.Stop()
	profState.traceFile.Close()
	profState.traceFile = nil
}

func handleProfileSignals() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM, syscall.SIGUSR1, syscall.SIGUSR2)

	for {
		select {
		case sig := <-c:
			writeAllProfiles("signal")

			if sig == syscall.SIGUSR1 || sig == syscall.SIGUSR2 {
				// Continue running - restart continuous profiles with new prefix
				advanceGeneration()
				restartContinuousProfiles()
			} else {
				// SIGINT/SIGTERM: dump and exit
				signal.Stop(c)
				close(profShutdown)
				logf("profiling: profiles written, re-raising %v", sig)
				syscall.Kill(syscall.Getpid(), sig.(syscall.Signal))
				return
			}

		case <-profShutdown:
			return
		}
	}
}

func periodicDumper() {
	ticker := time.NewTicker(profConfig.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			writeAllProfiles("periodic")
			advanceGeneration()
			restartContinuousProfiles()

		case <-profShutdown:
			return
		}
	}
}

func advanceGeneration() {
	profMu.Lock()
	defer profMu.Unlock()

	profState.generation++
	profState.currentPrefix = fmt.Sprintf("%s.%d", profState.basePrefix, profState.generation)
}

func restartContinuousProfiles() {
	if profConfig.cpuEnabled {
		if err := startCPUProfile(); err != nil {
			logProfileError("restart CPU profile", err)
		}
	}

	if profConfig.traceEnabled {
		if err := startTrace(); err != nil {
			logProfileError("restart trace", err)
		}
	}
}

func writeAllProfiles(trigger string) {
	elapsed := time.Since(profState.startTime).Round(time.Second)
	logf("profiling: writing profiles [trigger=%s, elapsed=%s, gen=%d]",
		trigger, elapsed, profState.generation)

	// Stop continuous profiles first (flushes data)
	stopCPUProfile()
	stopTrace()

	// Write point-in-time profiles
	if profConfig.heapEnabled {
		writeProfile("heap")
	}

	if profConfig.allocsEnabled {
		writeProfile("allocs")
	}

	if profConfig.goroutineEnabled {
		writeProfileWithDebug("goroutine", profConfig.goroutineDebug)
	}

	if profConfig.mutexRate > 0 {
		writeProfile("mutex")
	}

	if profConfig.blockRate > 0 {
		writeProfile("block")
	}

	if profConfig.threadcreateEnabled {
		writeProfile("threadcreate")
	}
}

func writeProfile(name string) {
	writeProfileWithDebug(name, 0)
}

func writeProfileWithDebug(name string, debug int) {
	p := pprof.Lookup(name)
	if p == nil {
		logProfileError(name, fmt.Errorf("profile not found"))
		return
	}

	path := fmt.Sprintf("%s.%s.pprof", profState.currentPrefix, name)
	f, err := os.Create(path)
	if err != nil {
		logProfileError(fmt.Sprintf("create %s", name), err)
		return
	}
	defer f.Close()

	if err := p.WriteTo(f, debug); err != nil {
		logProfileError(fmt.Sprintf("write %s", name), err)
	}
}

func logProfileConfig() {
	var enabled []string
	var settings []string

	if profConfig.cpuEnabled {
		enabled = append(enabled, "cpu")
	}
	if profConfig.heapEnabled {
		enabled = append(enabled, "heap")
	}
	if profConfig.allocsEnabled && !profConfig.heapEnabled {
		enabled = append(enabled, "allocs")
	}
	if profConfig.goroutineEnabled {
		g := "goroutine"
		if profConfig.goroutineDebug > 0 {
			g = fmt.Sprintf("goroutine(debug=%d)", profConfig.goroutineDebug)
		}
		enabled = append(enabled, g)
	}
	if profConfig.mutexRate > 0 {
		enabled = append(enabled, fmt.Sprintf("mutex(1/%d)", profConfig.mutexRate))
	}
	if profConfig.blockRate > 0 {
		enabled = append(enabled, fmt.Sprintf("block(>=%dns)", profConfig.blockRate))
	}
	if profConfig.threadcreateEnabled {
		enabled = append(enabled, "threadcreate")
	}
	if profConfig.traceEnabled {
		enabled = append(enabled, "trace")
	}

	if profConfig.memRate != defaultMemProfileRate {
		settings = append(settings, fmt.Sprintf("memrate=%d", profConfig.memRate))
	}
	if profConfig.interval > 0 {
		settings = append(settings, fmt.Sprintf("interval=%s", profConfig.interval))
	}

	if len(enabled) == 0 {
		logf("profiling: build tag enabled but no profiles configured")
		logf("profiling: set WG_PROFILE_ALL=1 or individual WG_PROFILE_* vars")
		return
	}

	logf("profiling: enabled [%s]", strings.Join(enabled, ", "))
	if len(settings) > 0 {
		logf("profiling: settings [%s]", strings.Join(settings, ", "))
	}
	logf("profiling: output prefix: %s", profState.basePrefix)
	logf("profiling: SIGUSR1/SIGUSR2=dump+continue, SIGINT/SIGTERM=dump+exit")
}

func logProfileError(context string, err error) {
	logf("profiling: %s: %v", context, err)
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// Environment variable helpers

func envString(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

func envBool(key string) bool {
	v := strings.ToLower(os.Getenv(key))
	return v == "1" || v == "true" || v == "yes"
}

func envSet(key string) bool {
	_, ok := os.LookupEnv(key)
	return ok
}

func envInt(key string, defaultVal int) int {
	v := os.Getenv(key)
	if v == "" {
		return defaultVal
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		logf("profiling: invalid %s=%q, using default %d", key, v, defaultVal)
		return defaultVal
	}
	return i
}

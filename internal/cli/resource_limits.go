package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const (
	cmdResourceLimitsRunJob        = "run-job"
	cmdResourceLimitsPressureCheck = "pressure-check"
	osNameLinux                    = "linux"
	unknownCommandPlaceholder      = "(unknown command)"

	bytesPerGiBFloat = float64(1024 * 1024 * 1024)
)

// ResourceLimitsOptions configures host and runtime overrides for
// `wskit resource-limits` subcommands in tests.
type ResourceLimitsOptions struct {
	OS                   string
	Root                 string
	CgroupRoot           string
	EffectiveUID         *int
	SystemStorePath      string
	SystemStoreOwner     *int
	LookupUID            func(name string) (int, error)
	MetricsReader        func(ctx context.Context, agentUser string, agentUID int) (resourcelimits.HostMetrics, error)
	CommandRunner        platform.CommandRunner
	DarwinPressureSource darwin.PressureSource
	DarwinJobStopper     darwin.JobStopper
	DarwinProcessLookup  darwin.ProcessLookup
	FreezePollInterval   time.Duration
}

type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.w == nil {
		return len(p), nil
	}
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	if err != nil {
		return n, fmt.Errorf("write output: %w", err)
	}
	return n, nil
}

func (c *countingWriter) Count() int64 {
	return c.n.Load()
}

// syncOutputWriters synchronises rawOut and rawErr before wrapping them in
// counting writers or warning sinks, sharing a single SyncWriter mutex whenever
// both point to the same underlying io.Writer (TSK-045 M10).
func syncOutputWriters(rawOut, rawErr io.Writer) (io.Writer, io.Writer) {
	syncOut := platform.NewSyncWriter(rawOut)
	if platform.SameWriter(rawOut, rawErr) {
		return syncOut, syncOut
	}
	return syncOut, platform.NewSyncWriter(rawErr)
}

func formatPreviewArgvSummary(wrapperArgv []string, cmdSummary string, omittedArgs int) string {
	parts := make([]string, 0, len(wrapperArgv)+2)
	for _, tok := range wrapperArgv {
		clean := redact.Line(tok)
		if strings.ContainsAny(clean, " \t\"'") {
			parts = append(parts, strconv.Quote(clean))
		} else {
			parts = append(parts, clean)
		}
	}
	parts = append(parts, strconv.Quote(cmdSummary))
	if omittedArgs > 0 {
		parts = append(parts, fmt.Sprintf("[%d arguments omitted]", omittedArgs))
	}
	return strings.Join(parts, " ")
}

type writerSink struct {
	w io.Writer
}

func (s writerSink) Deliver(ev contract.Event) {
	if s.w == nil || ev.Text == "" {
		return
	}
	_, _ = io.WriteString(s.w, ev.Text+"\n")
}

func wireResourceLimitsCommands(unit *cobra.Command, opts Options, flags *sharedFlags) {
	if planCmd := findChild(unit, contract.VerbPlan.String()); planCmd != nil {
		planCmd.Args = cobra.NoArgs
		planCmd.RunE = runResourceLimitsPlan(opts, flags, false)
	}
	if explainCmd := findChild(unit, contract.VerbExplain.String()); explainCmd != nil {
		explainCmd.Args = cobra.NoArgs
		explainCmd.RunE = runResourceLimitsPlan(opts, flags, true)
	}
	unit.AddCommand(
		newResourceLimitsRunJobCommand(opts, flags),
		newResourceLimitsPressureCheckCommand(opts, flags),
	)
}

func runResourceLimitsPlan(opts Options, flags *sharedFlags, explainOnly bool) func(*cobra.Command, []string) error {
	return runE(func(cmd *cobra.Command, _ []string) error {
		if flags.apply {
			return NewRefusal("plan-is-read-only", errors.New("resource-limits plan does not accept --apply"))
		}
		if err := refuseJSON(flags, cmd); err != nil {
			return err
		}
		osName := runtime.GOOS
		effectiveUID := os.Geteuid()
		invokerUID := os.Getuid()
		var lookupUID func(string) (int, error)
		var hostOpts []resourcelimits.OSHostOption

		if opts.ResourceLimits != nil {
			rl := opts.ResourceLimits
			if rl.OS != "" {
				osName = rl.OS
			}
			if rl.Root != "" {
				hostOpts = append(hostOpts, resourcelimits.WithRoot(rl.Root))
			}
			if rl.CgroupRoot != "" {
				hostOpts = append(hostOpts, resourcelimits.WithCgroupRoot(rl.CgroupRoot))
			}
			if rl.EffectiveUID != nil {
				effectiveUID = *rl.EffectiveUID
				hostOpts = append(hostOpts, resourcelimits.WithEffectiveUID(effectiveUID))
			}
			if rl.SystemStorePath != "" {
				hostOpts = append(hostOpts, resourcelimits.WithSystemBaselinePath(rl.SystemStorePath))
			}
			if rl.SystemStoreOwner != nil {
				hostOpts = append(hostOpts, resourcelimits.WithSystemBaselineOwner(*rl.SystemStoreOwner))
			}
			if rl.CommandRunner != nil {
				hostOpts = append(hostOpts, resourcelimits.WithCommandRunner(rl.CommandRunner))
			}
			lookupUID = rl.LookupUID
		}
		if effectiveUID != 0 {
			userPath := resourcelimits.DefaultUserBaselinePath(opts.Getenv("XDG_STATE_HOME"), opts.Getenv("HOME"))
			hostOpts = append(hostOpts, resourcelimits.WithUserBaselinePath(userPath))
		}

		agentName, agentUID, topo, resCfg, _, err := resolveConfiguredAgentAccount(flags.config, invokerUID, lookupUID)
		if err != nil {
			return err
		}
		if agentName == "" {
			if cur, uerr := user.Current(); uerr == nil {
				agentName = cur.Username
			}
		}

		var cmdRunner platform.CommandRunner
		if opts.ResourceLimits != nil {
			cmdRunner = opts.ResourceLimits.CommandRunner
		}
		if opts.ResourceLimits != nil && opts.ResourceLimits.MetricsReader != nil {
			reader := opts.ResourceLimits.MetricsReader
			hostOpts = append(hostOpts, resourcelimits.WithMetricsReader(func(ctx context.Context) (resourcelimits.HostMetrics, error) {
				return reader(ctx, agentName, agentUID)
			}))
		} else {
			hostOpts = append(hostOpts, resourcelimits.WithMetricsReader(func(ctx context.Context) (resourcelimits.HostMetrics, error) {
				return liveHostMetrics(ctx, osName, agentName, agentUID, cmdRunner)
			}))
		}

		host := resourcelimits.NewOSHost(osName, hostOpts...)
		unit := resourcelimits.New(host)
		p, err := unit.Plan(cmd.Context(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: osName},
			Topology: topo,
			Config:   resCfg,
		})
		if err != nil {
			return fmt.Errorf("resource-limits plan: %w", err)
		}
		explanation, err := unit.ExplainPlan(p.ID)
		if err != nil {
			return fmt.Errorf("explain resource-limits plan: %w", err)
		}
		var out strings.Builder
		if !explainOnly {
			out.WriteString("Plan ")
			out.WriteString(string(p.Digest))
			out.WriteString("\n")
		}
		out.WriteString(explanation)
		if _, err := io.WriteString(cmd.OutOrStdout(), out.String()); err != nil {
			return fmt.Errorf("write resource-limits plan: %w", err)
		}
		return nil
	})
}

func liveHostMetrics(ctx context.Context, osName, agentUser string, agentUID int, runner platform.CommandRunner) (resourcelimits.HostMetrics, error) {
	if osName == osNameLinux {
		adapter := &linux.ResourceAdapter{Runner: runner}
		facts, err := adapter.HostFacts(ctx, agentUser)
		if err != nil {
			return resourcelimits.HostMetrics{}, fmt.Errorf("read linux host facts: %w", err)
		}
		role := resourcelimits.RoleHeadless
		if facts.Desktop {
			role = resourcelimits.RoleDesktop
		}
		return resourcelimits.HostMetrics{
			AgentUser:         facts.Account.Name,
			AgentUID:          facts.Account.UID,
			AgentHome:         facts.Account.HomeDir,
			TotalRAMBytes:     facts.TotalRAMKiB * 1024,
			CPUCores:          facts.CPUCores,
			Role:              role,
			OOMDAvailable:     facts.OOMDAvailable,
			OOMDEnabled:       facts.OOMDEnabled,
			OOMDActive:        facts.OOMDActive,
			UserManagerActive: facts.UserManagerActive,
		}, nil
	}
	ramBytes, err := darwin.ReadTotalRAMBytes(ctx, runner, "")
	if err != nil {
		return resourcelimits.HostMetrics{}, fmt.Errorf("read macOS host RAM: %w", err)
	}
	return resourcelimits.HostMetrics{
		AgentUser:     agentUser,
		AgentUID:      agentUID,
		TotalRAMBytes: ramBytes,
		CPUCores:      runtime.NumCPU(),
		Role:          resourcelimits.RoleDesktop,
	}, nil
}

func newResourceLimitsRunJobCommand(opts Options, flags *sharedFlags) *cobra.Command {
	var (
		unitName    string
		sliceName   string
		target      string
		sessionID   string
		resumeCmd   string
		logPath     string
		policyPath  string
		cgroupRoot  string
		oomScoreAdj int
		memHighGiB  float64
		memMaxGiB   float64
	)
	cmd := &cobra.Command{
		Use:   cmdResourceLimitsRunJob + " -- COMMAND [ARGS...]",
		Short: "Preview or run a heavy Linux job in an isolated job scope (pass --apply to launch)",
		Args:  cobra.MinimumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if err := refuseJSON(flags, cmd); err != nil {
				return err
			}
			osName := runtime.GOOS
			if opts.ResourceLimits != nil && opts.ResourceLimits.OS != "" {
				osName = opts.ResourceLimits.OS
			}
			if osName != osNameLinux {
				return NewRefusal("linux-only", fmt.Errorf("resource-limits %s requires Linux (got %s)", cmdResourceLimitsRunJob, osName))
			}
			resume, err := resourcelimits.ResolveJobResumeCommand(target, sessionID, resumeCmd)
			if err != nil {
				return NewError(ClassUsage, fmt.Errorf("%w: %w", ErrUsage, err))
			}
			explicitUnitName := cmd.Flags().Changed("unit-name") && strings.TrimSpace(unitName) != ""
			previewUnitName := strings.TrimSpace(unitName)
			if previewUnitName == "" {
				var suffix [16]byte
				if _, rerr := rand.Read(suffix[:]); rerr == nil {
					previewUnitName = fmt.Sprintf("agent-job-%d-%s.scope", time.Now().UnixNano(), hex.EncodeToString(suffix[:]))
				} else {
					previewUnitName = fmt.Sprintf("agent-job-%d.scope", time.Now().UnixNano())
				}
			}
			if logPath == "" {
				logPath = resourcelimits.ResolveDefaultKillLogPath(opts.Getenv)
			}
			if opts.ResourceLimits != nil && opts.ResourceLimits.CgroupRoot != "" && cgroupRoot == "" {
				cgroupRoot = opts.ResourceLimits.CgroupRoot
			}
			effectiveSlice := sliceName
			if effectiveSlice == "" {
				effectiveSlice = linux.AgentJobsSliceName
			}
			if math.IsNaN(memHighGiB) || math.IsInf(memHighGiB, 0) || memHighGiB < 0 || memHighGiB*bytesPerGiBFloat >= float64(math.MaxUint64) {
				return NewError(ClassUsage, fmt.Errorf("%w: --memory-high-gib must be a finite non-negative number", ErrUsage))
			}
			if math.IsNaN(memMaxGiB) || math.IsInf(memMaxGiB, 0) || memMaxGiB < 0 || memMaxGiB*bytesPerGiBFloat >= float64(math.MaxUint64) {
				return NewError(ClassUsage, fmt.Errorf("%w: --memory-max-gib must be a finite non-negative number", ErrUsage))
			}
			memHigh := uint64(memHighGiB * bytesPerGiBFloat)
			memMax := uint64(memMaxGiB * bytesPerGiBFloat)
			effectivePolicyPath := policyPath
			if effectivePolicyPath == "" {
				effectivePolicyPath = resourcelimits.PathResourcePolicyConf
			}
			if memMax == 0 && effectivePolicyPath != "" {
				if cfg, cfgErr := linux.ReadResourcePolicyConfig(effectivePolicyPath); cfgErr == nil {
					memHigh = cfg.JobMemoryHighBytes
					memMax = cfg.JobMemoryMaxBytes
				}
			}

			var scorePtr *int
			if cmd.Flags().Changed("oom-score-adjust") {
				scoreVal := oomScoreAdj
				scorePtr = &scoreVal
			}
			previewSpec := linux.JobScopeSpec{
				UnitName:        previewUnitName,
				Slice:           effectiveSlice,
				MemoryHighBytes: memHigh,
				MemoryMaxBytes:  memMax,
				OOMScoreAdjust:  scorePtr,
				Command:         args,
			}
			argv, err := linux.JobScopeArgv("", previewSpec)
			if err != nil {
				return NewError(ClassUsage, fmt.Errorf("%w: %w", ErrUsage, err))
			}

			if !flags.apply {
				cmdSummary, omittedArgs := redact.CommandSummaryArgvCount(args)
				if cmdSummary == "" {
					cmdSummary = unknownCommandPlaceholder
				}
				wrapperPrefix := argv[:len(argv)-len(args)]
				resumePreview := redact.ResumePreviewSummary(resume)
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), //nolint:forbidigo // writes to cobra stdout
					"Preview job scope %q (slice=%q, memory_high=%.2f GiB, memory_max=%.2f GiB)\nResume command: %s\nKill log: %q\nCommand summary: %q (%d arguments omitted from preview)\nScope launch: %s\nPreview only: pass --apply to launch this job scope.\n",
					redact.Line(previewUnitName), redact.Line(effectiveSlice), float64(memHigh)/bytesPerGiBFloat, float64(memMax)/bytesPerGiBFloat,
					resumePreview, redact.Line(logPath), cmdSummary, omittedArgs,
					formatPreviewArgvSummary(wrapperPrefix, cmdSummary, omittedArgs),
				); err != nil {
					return fmt.Errorf("write run-job preview: %w", err)
				}
				return nil
			}

			uid := os.Getuid()
			syncOut, syncErr := syncOutputWriters(cmd.OutOrStdout(), cmd.ErrOrStderr())
			sink := writerSink{w: syncErr}
			rt := resourcelimits.NewJobRuntime(logPath, policyPath, cgroupRoot, uid, sink, contract.RunID("run-job"))
			if opts.ResourceLimits != nil {
				if opts.ResourceLimits.CommandRunner != nil {
					rt.Launcher.Runner = opts.ResourceLimits.CommandRunner
				}
				if opts.ResourceLimits.FreezePollInterval > 0 {
					rt.FreezePollInterval = opts.ResourceLimits.FreezePollInterval
				}
			}

			stdoutStream := &countingWriter{w: syncOut}
			stderrStream := &countingWriter{w: syncErr}
			reqScopeName := ""
			if explicitUnitName {
				reqScopeName = previewUnitName
			}
			req := resourcelimits.JobRunRequest{
				ScopeName:       reqScopeName,
				Slice:           sliceName,
				Target:          target,
				SessionID:       sessionID,
				ResumeCommand:   resume,
				MemoryHighBytes: memHigh,
				MemoryMaxBytes:  memMax,
				OOMScoreAdjust:  scorePtr,
				Stdout:          stdoutStream,
				Stderr:          stderrStream,
				MaxCaptureBytes: linux.DefaultJobCaptureBytes,
				Command:         args,
			}
			outcome, runErr := rt.RunJob(cmd.Context(), req)
			closeErr := rt.Close(context.WithoutCancel(cmd.Context()))
			reportedScope := outcome.ScopeName
			if reportedScope == "" {
				reportedScope = previewUnitName
			}

			if stdoutStream.Count() == 0 && outcome.ExecResult.Stdout != "" {
				_, _ = io.WriteString(syncOut, outcome.ExecResult.Stdout)
			}
			if stderrStream.Count() == 0 && outcome.ExecResult.Stderr != "" {
				_, _ = io.WriteString(syncErr, outcome.ExecResult.Stderr)
			}
			if combined := errors.Join(runErr, closeErr); combined != nil {
				return fmt.Errorf("run job %s: %w", redact.Line(reportedScope), combined)
			}
			if outcome.ExecResult.ExitCode != 0 {
				return fmt.Errorf("job %s exited with status %d", redact.Line(reportedScope), outcome.ExecResult.ExitCode)
			}
			return nil
		}),
	}
	f := cmd.Flags()
	f.StringVar(&unitName, "unit-name", "", "transient systemd .scope unit name")
	f.StringVar(&sliceName, "slice", "", "target systemd slice (default agent-work-jobs.slice)")
	f.StringVar(&target, "target", "", "agentctl target name for resume commands")
	f.StringVar(&sessionID, "session", "", "agentctl session ID for resume commands")
	f.StringVar(&resumeCmd, "resume-command", "", "explicit resume command if not using agentctl target/session")
	f.StringVar(&logPath, "log-path", "", "override kill log path (defaults to private user state)")
	f.StringVar(&policyPath, "policy-path", "", "override resource-limits.conf path")
	f.StringVar(&cgroupRoot, "cgroup-root", "", "override cgroup v2 root")
	f.IntVar(&oomScoreAdj, "oom-score-adjust", 0, "override job choom oom_score_adj (0..1000)")
	f.Float64Var(&memHighGiB, "memory-high-gib", 0, "override per-job MemoryHigh in GiB")
	f.Float64Var(&memMaxGiB, "memory-max-gib", 0, "override per-job MemoryMax in GiB")
	return cmd
}

func newResourceLimitsPressureCheckCommand(opts Options, flags *sharedFlags) *cobra.Command {
	var (
		admitOnly bool
		logPath   string
		jobSpecs  []string
	)
	cmd := &cobra.Command{
		Use:   cmdResourceLimitsPressureCheck,
		Short: "Check macOS memory pressure admission and preview or stop the newest verified heavy job at critical pressure (pass --apply --approve-plan to stop)",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if err := refuseJSON(flags, cmd); err != nil {
				return err
			}
			osName := runtime.GOOS
			if opts.ResourceLimits != nil && opts.ResourceLimits.OS != "" {
				osName = opts.ResourceLimits.OS
			}
			if osName != "darwin" && osName != "macos" {
				return NewRefusal("darwin-only", fmt.Errorf("resource-limits %s requires macOS (got %s)", cmdResourceLimitsPressureCheck, osName))
			}
			var jobs []darwin.TrackedJob
			if len(jobSpecs) > 0 {
				var err error
				jobs, err = parseTrackedJobFlags(jobSpecs)
				if err != nil {
					return NewError(ClassUsage, err)
				}
			}
			if logPath == "" {
				logPath = resourcelimits.ResolveDefaultKillLogPath(opts.Getenv)
			}
			var src darwin.PressureSource
			var stopper darwin.JobStopper
			var lookup darwin.ProcessLookup
			if opts.ResourceLimits != nil {
				src = opts.ResourceLimits.DarwinPressureSource
				stopper = opts.ResourceLimits.DarwinJobStopper
				lookup = opts.ResourceLimits.DarwinProcessLookup
				if stopper == nil && lookup != nil {
					stopper = darwin.SignalJobStopper{Lookup: lookup}
				}
			}
			syncOut, syncErr := syncOutputWriters(cmd.OutOrStdout(), cmd.ErrOrStderr())
			sink := writerSink{w: syncErr}
			mon := resourcelimits.NewDarwinPressureMonitor(src, stopper, logPath, sink, contract.RunID("pressure-check"))
			if lookup != nil {
				mon.Runner.Lookup = lookup
			}
			if admitOnly || len(jobs) == 0 {
				dec, err := mon.Admit(cmd.Context())
				if err != nil {
					return fmt.Errorf("macOS pressure check: %w", err)
				}
				if _, err := fmt.Fprintf(syncOut, "macOS memory pressure: %s (admit=%v): %s\n", dec.Level, dec.Admitted, dec.Reason); err != nil { //nolint:forbidigo // writes to cobra stdout
					return fmt.Errorf("write pressure check output: %w", err)
				}
				return nil
			}
			if !flags.apply {
				dec, candidate, err := mon.Preview(cmd.Context(), jobs)
				if err != nil {
					return fmt.Errorf("macOS pressure preview: %w", err)
				}
				if _, err := fmt.Fprintf(syncOut, "macOS memory pressure: %s (admit=%v): %s\n", dec.Level, dec.Admitted, dec.Reason); err != nil { //nolint:forbidigo // writes to cobra stdout
					return fmt.Errorf("write pressure check output: %w", err)
				}
				if dec.Level != darwin.PressureCritical {
					if _, err := fmt.Fprintf(syncOut, "Preview only: pressure is %s; no heavy job would be stopped.\n", dec.Level); err != nil { //nolint:forbidigo // writes to cobra stdout
						return fmt.Errorf("write pressure preview: %w", err)
					}
					return nil
				}
				if candidate == nil {
					if _, err := fmt.Fprintf(syncOut, "Preview only: no verified live heavy job matches tracked records; no job would be stopped.\n"); err != nil { //nolint:forbidigo // writes to cobra stdout
						return fmt.Errorf("write pressure preview: %w", err)
					}
					return nil
				}
				digest := darwin.JobIdentityDigest(*candidate)
				cmdSrc := candidate.Command
				if candidate.Observed != nil && candidate.Observed.Command != "" {
					cmdSrc = candidate.Observed.Command
				}
				cmdSummary := redact.CommandSummary(cmdSrc)
				if cmdSummary == "" {
					cmdSummary = unknownCommandPlaceholder
				}
				resumePreview := redact.ResumePreviewSummary(candidate.ResumeCommand)
				if _, err := fmt.Fprintf(syncOut, //nolint:forbidigo // writes to cobra stdout
					"Preview only: would stop verified heavy job %q (pid=%d, command=%q, resume=%s, approval=%s); pass --apply --approve-plan %s to signal and record.\n",
					redact.Line(candidate.JobID), candidate.PID, cmdSummary, resumePreview, digest, digest); err != nil {
					return fmt.Errorf("write pressure preview: %w", err)
				}
				return nil
			}
			res, err := mon.CheckAndEnforceApprovedWithDecision(cmd.Context(), jobs, flags.approvePlan)
			if res.Decision.Level.Valid() {
				if _, werr := fmt.Fprintf(syncOut, "macOS memory pressure: %s (admit=%v): %s\n", res.Decision.Level, res.Decision.Admitted, res.Decision.Reason); werr != nil { //nolint:forbidigo // writes to cobra stdout
					return fmt.Errorf("write pressure check output: %w", werr)
				}
			}
			if err != nil {
				switch {
				case errors.Is(err, darwin.ErrApprovalRequired):
					return NewRefusal("approval-required", err)
				case errors.Is(err, darwin.ErrApprovalMismatch):
					return NewRefusal("approval-mismatch", err)
				case errors.Is(err, darwin.ErrApprovalTargetStale):
					return NewRefusal("approval-stale", err)
				default:
					return fmt.Errorf("macOS pressure enforce: %w", err)
				}
			}
			if res.Record != nil {
				if _, werr := fmt.Fprintf(syncOut, "Stopped verified heavy job %q (pid=%d, command=%q); logged to %q.\n", //nolint:forbidigo // writes to cobra stdout
					res.Record.Scope, res.Record.PID, res.Record.Command, redact.Line(logPath)); werr != nil {
					return fmt.Errorf("write pressure enforce output: %w", werr)
				}
				return nil
			}
			if res.Decision.Level != darwin.PressureCritical {
				if _, werr := fmt.Fprintf(syncOut, "Pressure is %s; no heavy job stopped.\n", res.Decision.Level); werr != nil { //nolint:forbidigo // writes to cobra stdout
					return fmt.Errorf("write pressure enforce output: %w", werr)
				}
			} else if res.NoLiveMatch {
				if _, werr := fmt.Fprintf(syncOut, "No verified live heavy job matches tracked records; no job stopped.\n"); werr != nil { //nolint:forbidigo // writes to cobra stdout
					return fmt.Errorf("write pressure enforce output: %w", werr)
				}
			}
			return nil
		}),
	}
	f := cmd.Flags()
	f.BoolVar(&admitOnly, "admit-only", false, "check admission only without stopping running jobs")
	f.StringVar(&logPath, "log-path", "", "override kill log path (defaults to private user state)")
	f.StringArrayVar(&jobSpecs, "job", nil, "tracked job formatted as id|pid|started_rfc3339|session|resume|command (repeatable)")
	return cmd
}

func parseTrackedJobFlags(specs []string) ([]darwin.TrackedJob, error) {
	jobs := make([]darwin.TrackedJob, 0, len(specs))
	for i, raw := range specs {
		parts := strings.SplitN(raw, "|", 6)
		if len(parts) != 6 {
			return nil, fmt.Errorf("%w: invalid --job #%d: expected 6 pipe-separated fields (id|pid|started_rfc3339|session|resume|command)", ErrUsage, i+1)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("%w: invalid --job #%d: pid must be a positive integer", ErrUsage, i+1)
		}
		started, err := time.Parse(time.RFC3339, strings.TrimSpace(parts[2]))
		if err != nil {
			return nil, fmt.Errorf("%w: invalid --job #%d: started timestamp must be valid RFC3339", ErrUsage, i+1)
		}
		job := darwin.TrackedJob{
			JobID:         strings.TrimSpace(parts[0]),
			PID:           pid,
			StartedAt:     started,
			SessionID:     strings.TrimSpace(parts[3]),
			ResumeCommand: strings.TrimSpace(parts[4]),
			Command:       strings.TrimSpace(parts[5]),
		}
		if err := darwin.ValidateTrackedJob(job); err != nil {
			return nil, fmt.Errorf("%w: invalid --job #%d: %w", ErrUsage, i+1, err)
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

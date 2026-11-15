// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package round

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"latere.ai/x/agon/internal/agent"
	"latere.ai/x/agon/internal/ansi"
	"latere.ai/x/agon/internal/critic"
	"latere.ai/x/agon/internal/ledger"
	"latere.ai/x/agon/internal/state"

	"latere.ai/x/pkg/wait"
)

// Proposer is the orchestrator's view of the proposer driver.
type Proposer interface {
	FirstRound(ctx context.Context, pointer string) (*agent.ProposerResult, error)
	NextRound(ctx context.Context, forkID, pointer string) (*agent.ProposerResult, error)
}

// CriticFactory produces a Critic for the given fork index.
type CriticFactory func(forkIdx int) agent.Critic

// Engine is the orchestration core; it integrates [09]-[18] and emits
// the *Summary that [22]/[23] consume.
//
// MaxRounds is the per-fork cap on internal rounds. Each fork
// alternates critic (odd rounds) and proposer (even rounds), so a
// user-facing "turn" (one critic message + one proposer message) is
// two internal rounds. Callers set MaxRounds = 2 × the user's turn count.
//
// HeartbeatInterval throttles the "still running, Ns elapsed" line
// the engine emits while an agent call is in flight. Zero means use
// the package default (10s). Negative disables the heartbeat
// entirely (tests can also set Progress=nil to silence everything).
type Engine struct {
	Sess              *state.Session
	Cwd               string
	ForkCount         int
	Proposer          Proposer
	NewCritic         CriticFactory
	MaxRounds         int
	CostCap           int
	TaskContext       string
	DiffPatch         string
	HeartbeatInterval time.Duration
	// Progress is the writer used for per-fork and per-round progress
	// lines. nil means silent; callers set an io.Writer (typically
	// os.Stderr) to surface progress.
	Progress io.Writer
	// Styled controls whether progress lines carry ANSI color
	// escapes. Callers enable this when the progress sink is a TTY;
	// piped or redirected output stays plain so log files don't fill
	// with raw escape codes.
	Styled bool
	// AllowStyleAttacks forwards the TOML allow_style_attacks key to the
	// critic parser so style-shaped attacks are kept instead of dropped.
	AllowStyleAttacks bool
}

// Role colors used to decorate progress lines when Styled is true.
// The escape codes themselves live in internal/ansi.
const (
	roleCriticColor = ansi.Magenta
	roleProposerCol = ansi.Green
)

// decorate styles a finished progress line. Cheap string-level
// replacement is fine here because the orchestrator emits the line
// from a single template each call - no risk of double-coloring.
func (e *Engine) decorate(line string) string {
	if !e.Styled {
		return line
	}
	line = strings.Replace(line, "[adversarial]", ansi.Bold+ansi.Cyan+"[adversarial]"+ansi.Reset, 1)
	line = colorRoleWord(line, " critic ", roleCriticColor)
	line = colorRoleWord(line, " proposer ", roleProposerCol)
	line = strings.Replace(line, "still running", ansi.Dim+"still running"+ansi.Reset, 1)
	line = strings.Replace(line, "steady state reached", ansi.Green+"steady state reached"+ansi.Reset, 1)
	line = strings.Replace(line, "terminated max-turn", ansi.Yellow+"terminated max-turn"+ansi.Reset, 1)
	for _, w := range []string{"terminated cost-cap", "terminated malformed-output"} {
		line = strings.Replace(line, w, ansi.Red+w+ansi.Reset, 1)
	}
	return line
}

// colorRoleWord colors the role token (e.g. " critic " or
// " proposer ") inside line. The bracketing spaces are intentional:
// they keep the match anchored to the orchestrator's own progress
// templates and avoid accidentally coloring a literal "critic"
// inside a topic name.
func colorRoleWord(line, word, color string) string {
	if !strings.Contains(line, word) {
		return line
	}
	colored := " " + color + strings.TrimSpace(word) + ansi.Reset + " "
	return strings.Replace(line, word, colored, 1)
}

// DefaultHeartbeatInterval is how often the engine reminds the user
// that a long agent call is still running. Picked to match a typical
// claude --print latency floor: anything under this and the message
// is noise; over and the user starts wondering if it crashed.
const DefaultHeartbeatInterval = 10 * time.Second

// heartbeatTick returns the resolved interval; 0 means use the
// package default, negative means disabled.
func (e *Engine) heartbeatTick() time.Duration {
	if e.HeartbeatInterval == 0 {
		return DefaultHeartbeatInterval
	}
	return e.HeartbeatInterval
}

// startHeartbeat kicks off a goroutine that prints "still running, Ns
// elapsed" every tick until the returned stop function is invoked.
// The goroutine is a no-op when Progress is nil or the interval is
// non-positive, so callers can defer stop unconditionally.
func (e *Engine) startHeartbeat(ctx context.Context, start time.Time, prefix string) func() {
	tick := e.heartbeatTick()
	if e.Progress == nil || tick <= 0 {
		return func() {}
	}
	// Derived from the caller's context so a canceled run stops the
	// heartbeat with it rather than leaving a goroutine ticking on a
	// background context nobody can cancel.
	ctx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		wait.Every(ctx, tick, func(context.Context) {
			e.progf("%s: still running, %ds elapsed", prefix, int(time.Since(start).Seconds()))
		})
	}()
	// stop() blocks until the goroutine has returned, so a tick that is
	// mid-write to e.Progress completes before the main loop's next write
	// to the same writer. Without the wait the two writes race on a bare
	// os.Stderr.
	return func() { cancel(); <-finished }
}

func (e *Engine) progf(format string, args ...any) {
	if e.Progress == nil {
		return
	}
	line := fmt.Sprintf(format, args...)
	_, _ = fmt.Fprintln(e.Progress, e.decorate(line))
}

// Summary is what Run returns on a successful end-to-end run.
type Summary struct {
	Sess        *state.Session
	Termination TerminationReason
	Forks       []ForkOutcome
	TokensUsed  int
	Usage       agent.TokenUsage
	// USD is the run-level total cost reported by the agent CLIs,
	// summed across every fork and round. Zero when the agents do
	// not surface a total_cost_usd field (e.g. codex critic, mocks).
	USD         float64
	WallSeconds int
	Unresolved  int
	// CostCap is the token budget the run was configured with (zero means
	// unbounded); EndedAt is when the run finished its last round.
	CostCap int
	EndedAt time.Time
}

// ForkOutcome carries the per-fork termination + last round. Topic is
// the lens the critic declared in R1 (the "aspect:" line of its
// markdown output) and is empty if R1 never completed.
type ForkOutcome struct {
	Index       int
	Topic       string
	Rounds      int
	Termination TerminationReason
	Usage       ForkUsage
}

// ForkUsage aggregates one fork's token consumption split by role.
// Critic and Proposer both contain TokenUsage broken down into input,
// output, cache_creation, cache_read; Total is the convenience sum.
// CriticUSD, ProposerUSD and TotalUSD mirror the same split for the
// total_cost_usd field reported by the agent CLIs (zero when the agent
// does not surface it). Stored to <session>/forks/critic-N/stats.json
// and surfaced on the completion progress line.
type ForkUsage struct {
	Critic      agent.TokenUsage `json:"critic"`
	Proposer    agent.TokenUsage `json:"proposer"`
	Total       agent.TokenUsage `json:"total"`
	CriticUSD   float64          `json:"critic_usd"`
	ProposerUSD float64          `json:"proposer_usd"`
	TotalUSD    float64          `json:"total_usd"`
	// Rounds is the per-round breakdown in execution order, useful for
	// spotting the round where the cache went cold.
	Rounds []Usage `json:"rounds"`
}

// Usage records one critic-or-proposer round's token consumption.
// Sits in ForkUsage.Rounds; package-qualified name is round.Usage.
// USD is the agent-reported total_cost_usd for that round (zero when
// the agent does not surface it).
type Usage struct {
	Round int              `json:"round"`
	Role  string           `json:"role"`
	Usage agent.TokenUsage `json:"usage"`
	USD   float64          `json:"usd"`
	MS    int              `json:"ms"`
}

// ErrAgentFatal wraps a subprocess failure that ends a fork.
var ErrAgentFatal = errors.New("adversarial agent fatal error")

var defenseLineRE = regexp.MustCompile(`(?m)^\s*(concede|rebut|push-back)\s+(c\d+-\d+)\b`)

// Run executes the orchestrator. Forks run serially.
func (e *Engine) Run(ctx context.Context) (*Summary, error) {
	det := &Detector{}
	cost := NewCostMeter(e.CostCap)
	start := time.Now()
	sum := &Summary{Sess: e.Sess, Termination: TermSteadyState, CostCap: e.CostCap}

	for forkIdx := 1; forkIdx <= e.ForkCount; forkIdx++ {
		if ctx.Err() != nil {
			sum.Termination = TermInterrupted
			break
		}
		priorTopics := claimedTopics(sum.Forks)
		outcome, runStop, err := e.runFork(ctx, forkIdx, priorTopics, det, cost)
		sum.Forks = append(sum.Forks, outcome)
		if err != nil {
			return nil, err
		}
		if runStop != "" {
			sum.Termination = runStop
			break
		}
		if outcome.Termination == TermMaxTurn {
			sum.Termination = TermMaxTurn
		}
	}

	// Finalize unresolved.
	agg, err := ledger.Aggregate(e.Sess)
	if err != nil {
		return nil, err
	}
	for id, r := range agg {
		if r.Status == ledger.StatusOpen || r.Status == ledger.StatusRebutted {
			r.Status = ledger.StatusUnresolved
			if err := ledger.Append(e.Sess, r); err != nil {
				return nil, fmt.Errorf("record %s as unresolved: %w", id, err)
			}
			agg[id] = r
		}
	}
	for _, r := range agg {
		if r.Status == ledger.StatusUnresolved {
			sum.Unresolved++
		}
	}
	sum.TokensUsed = cost.Used()
	for _, f := range sum.Forks {
		sum.Usage.Add(f.Usage.Total)
		sum.USD += f.Usage.TotalUSD
	}
	sum.EndedAt = time.Now().UTC()
	sum.WallSeconds = int(sum.EndedAt.Sub(start).Seconds())
	return sum, nil
}

func (e *Engine) runFork(ctx context.Context, forkIdx int, priorTopics []string, det *Detector, cost *CostMeter) (ForkOutcome, TerminationReason, error) {
	out := ForkOutcome{Index: forkIdx}
	cri := e.NewCritic(forkIdx)
	// R1 starts in auto mode; the critic declares its topic in the
	// reply, the orchestrator captures it after R1 and locks subsequent
	// rounds to that topic.
	a := critic.Auto(forkIdx, e.ForkCount, priorTopics)
	var (
		forkID   string
		hist     []ForkHistory
		runStop  TerminationReason
		priorIDs []string
	)

	e.progf("[adversarial] fork %d/%d: starting (topic to be declared in R1)", forkIdx, e.ForkCount)

	for round := 1; round <= e.MaxRounds; round++ {
		if ctx.Err() != nil {
			runStop = TermInterrupted
			break
		}
		if cost.ExceedsCap() {
			runStop = TermCostCap
			break
		}
		out.Rounds = round
		roundStart := time.Now()
		if round%2 == 1 {
			// Critic round.
			prefix := fmt.Sprintf("[adversarial] fork %d/%d %s: T%d critic", forkIdx, e.ForkCount, forkLabel(out.Topic), turnOf(round))
			e.progf("%s running...", prefix)
			stop := e.startHeartbeat(ctx, roundStart, prefix)
			res, stats, err := e.criticRound(ctx, cri, a, forkIdx, round, priorIDs)
			stop()
			if err != nil {
				// A canceled parent context (Ctrl-C / SIGTERM) surfaces
				// here as an agent error. Treat it as an interrupt so the
				// finalize/summary path still runs and already-completed
				// rounds are persisted, rather than as a fatal error that
				// discards the run. The per-call deadline lives in a child
				// context inside agent.Exec, so a genuine timeout leaves
				// the parent ctx.Err() nil and still falls through below.
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					runStop = TermInterrupted
					break
				}
				return out, "", fmt.Errorf("%w: critic %d round %d: %w", ErrAgentFatal, forkIdx, round, err)
			}
			// Capture the declared topic the first time we see one and
			// lock subsequent rounds to it. Without this R3+ would still
			// run under the auto skeleton and the critic could drift.
			if out.Topic == "" && res.declaredTopic != "" {
				out.Topic = res.declaredTopic
				a = critic.Locked(forkIdx, e.ForkCount, out.Topic)
			}
			cost.Add(res.tokens)
			out.Usage.Critic.Add(res.usage)
			out.Usage.Total.Add(res.usage)
			out.Usage.CriticUSD += res.usd
			out.Usage.TotalUSD += res.usd
			out.Usage.Rounds = append(out.Usage.Rounds, Usage{
				Round: round, Role: "critic", Usage: res.usage, USD: res.usd,
				MS: int(time.Since(roundStart).Milliseconds()),
			})
			e.progf("[adversarial] fork %d/%d %s: T%d critic done in %s (new=%d, re-attack=%d, withdraw=%d, dropped=%d) %s",
				forkIdx, e.ForkCount, forkLabel(out.Topic), turnOf(round), fmtDur(time.Since(roundStart)),
				stats.KeptIntroduce, stats.KeptReAttack, stats.KeptWithdraw,
				stats.DroppedNoReproduce+stats.DroppedStyle+stats.DroppedCrossAspect,
				fmtUsage(res.usage, res.usd))
			hist = append(hist, ForkHistory{
				Round: round, NewAttacks: stats.KeptIntroduce, ReAttacks: stats.KeptReAttack,
				Withdrawn: stats.KeptWithdraw,
				// A reply that cannot be parsed at all counts the same as one
				// whose sections are all dropped: spec 026 ends the fork
				// after two such rounds in a row.
				MalformedFlag: res.malformed || (stats.Total > 0 && (stats.KeptIntroduce+stats.KeptReAttack+stats.KeptWithdraw) == 0),
			})
			if res.malformed {
				e.progf("[adversarial] fork %d/%d %s: T%d critic reply is malformed (no attack header); raw reply kept in the round file",
					forkIdx, e.ForkCount, forkLabel(out.Topic), turnOf(round))
			}
			priorIDs = res.priorIDs
			if det.MalformedTwice(hist) {
				runStop = TermMalformedOutput
				break
			}
			if det.SteadyState(hist) {
				out.Termination = TermSteadyState
				e.progf("[adversarial] fork %d/%d %s: steady state reached at T%d", forkIdx, e.ForkCount, forkLabel(out.Topic), turnOf(round))
				break
			}
		} else {
			// Proposer round.
			prefix := fmt.Sprintf("[adversarial] fork %d/%d %s: T%d proposer", forkIdx, e.ForkCount, forkLabel(out.Topic), turnOf(round))
			e.progf("%s running...", prefix)
			// The proposer runs with the repository as its working
			// directory, so the pointer names the round file by absolute
			// path; a session-relative path would resolve to nothing there.
			criticFile := e.Sess.Path(filepath.Join("forks", fmt.Sprintf("critic-%d", forkIdx), "rounds", fmt.Sprintf("r%d-critic.md", round-1)))
			pointer := fmt.Sprintf("Some comments at @%s. Please resolve or respond. If you disagree, please raise it.", criticFile)
			var pr *agent.ProposerResult
			var err error
			// Snapshot the cwd's already-modified file set before the
			// proposer runs so we can diff against it afterwards and
			// attribute only this round's edits. A non-git cwd (e.g. in
			// tests) yields an error we degrade to an empty baseline.
			before, beforeErr := state.ChangedFilesAfter(ctx, e.Cwd, nil)
			if beforeErr != nil {
				e.progf("[adversarial] fork %d/%d: changed-files snapshot failed: %v", forkIdx, e.ForkCount, beforeErr)
				before = nil
			}
			stop := e.startHeartbeat(ctx, roundStart, prefix)
			if forkID == "" {
				pr, err = e.Proposer.FirstRound(ctx, pointer)
				if err == nil {
					forkID = pr.ForkID
					if werr := state.WriteProposerState(e.Sess, forkIdx, &state.ProposerState{
						Agent: "claude", ForkSessionID: forkID,
					}); werr != nil {
						return out, "", fmt.Errorf("write proposer state for fork %d: %w", forkIdx, werr)
					}
				}
			} else {
				pr, err = e.Proposer.NextRound(ctx, forkID, pointer)
			}
			stop()
			if err != nil {
				// See the critic branch above: a canceled parent context
				// is an interrupt, not a fatal error, so let finalize run.
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					runStop = TermInterrupted
					break
				}
				return out, "", fmt.Errorf("%w: proposer fork %d round %d: %w", ErrAgentFatal, forkIdx, round, err)
			}
			// Attribute the files this round changed: everything modified
			// in cwd that was not already modified before the call. The
			// proposer never reports this itself, so without this the
			// ledger ConcessionFiles and the round markdown stay empty.
			if changed, cerr := state.ChangedFilesAfter(ctx, e.Cwd, before); cerr != nil {
				e.progf("[adversarial] fork %d/%d: changed-files diff failed: %v", forkIdx, e.ForkCount, cerr)
			} else {
				pr.ChangedFiles = changed
			}
			cost.Add(pr.Tokens)
			out.Usage.Proposer.Add(pr.Usage)
			out.Usage.Total.Add(pr.Usage)
			out.Usage.ProposerUSD += pr.USD
			out.Usage.TotalUSD += pr.USD
			out.Usage.Rounds = append(out.Usage.Rounds, Usage{
				Round: round, Role: "proposer", Usage: pr.Usage, USD: pr.USD,
				MS: int(pr.Duration.Milliseconds()),
			})
			var body strings.Builder
			body.WriteString(pr.Response + "\n\n---\nmodified-files:\n")
			for _, f := range pr.ChangedFiles {
				body.WriteString("  - " + f + "\n")
			}
			if err := state.WriteRound(e.Sess, forkIdx, round, state.RoleProposer, []byte(body.String())); err != nil {
				return out, "", err
			}
			if err := state.AppendTranscript(e.Sess, &state.TranscriptRecord{
				TS: time.Now().UTC(), Fork: forkIdx, Round: round, Role: "proposer",
				Path: filepath.Join("forks", fmt.Sprintf("critic-%d", forkIdx), "rounds", fmt.Sprintf("r%d-proposer.md", round)),
				MS:   int(pr.Duration.Milliseconds()),
			}); err != nil {
				return out, "", fmt.Errorf("append transcript: %w", err)
			}
			conceded, rebutted, ignored, err := updateLedgerFromDefense(e.Sess, forkIdx, pr.Response, pr.ChangedFiles, round)
			if err != nil {
				return out, "", err
			}
			for _, id := range ignored {
				e.progf("[adversarial] fork %d/%d: ignored defense of %s: no such attack in this fork", forkIdx, e.ForkCount, id)
			}
			e.progf("[adversarial] fork %d/%d %s: T%d proposer done in %s (conceded=%d, rebutted=%d, files=%d) %s",
				forkIdx, e.ForkCount, forkLabel(out.Topic), turnOf(round), fmtDur(time.Since(roundStart)),
				conceded, rebutted, len(pr.ChangedFiles), fmtUsage(pr.Usage, pr.USD))
		}
	}
	if runStop != "" {
		out.Termination = runStop
	} else if out.Termination == "" {
		out.Termination = TermMaxTurn
	}
	if err := state.WriteForkStats(e.Sess, forkIdx, forkStatsFile{
		Schema:      schemaForkStats,
		ForkIndex:   forkIdx,
		Topic:       out.Topic,
		Rounds:      out.Rounds,
		Termination: string(out.Termination),
		Usage:       out.Usage,
	}); err != nil {
		return out, "", err
	}
	u := out.Usage.Total
	e.progf("[adversarial] fork %d/%d %s: terminated %s after R%d (in=%d out=%d cache_create=%d cache_read=%d total=%d cost=$%.4f)",
		forkIdx, e.ForkCount, forkLabel(out.Topic), out.Termination,
		out.Rounds, u.Input, u.Output, u.CacheCreate, u.CacheRead, u.Total(), out.Usage.TotalUSD)
	return out, runStop, nil
}

const schemaForkStats = "adversarial.fork-stats.v0"

type forkStatsFile struct {
	Schema      string    `json:"schema"`
	ForkIndex   int       `json:"fork_index"`
	Topic       string    `json:"topic"`
	Rounds      int       `json:"rounds"`
	Termination string    `json:"termination"`
	Usage       ForkUsage `json:"usage"`
}

// claimedTopics collects every non-empty topic critics in already-run
// forks declared, so the next fork's auto prompt can ask for a
// distinct angle.
func claimedTopics(forks []ForkOutcome) []string {
	out := make([]string, 0, len(forks))
	for _, f := range forks {
		if f.Topic != "" {
			out = append(out, f.Topic)
		}
	}
	return out
}

// forkLabel renders the topic in progress lines, falling back to
// "(topic pending)" before the critic has declared.
func forkLabel(topic string) string {
	if topic == "" {
		return "(topic pending)"
	}
	return topic
}

// turnOf maps an internal round number to its user-facing turn. Turns
// pair odd (critic) and even (proposer) rounds: R1+R2 = T1, R3+R4 =
// T2, ... This is the user-facing turn count callers expose.
func turnOf(round int) int {
	return (round + 1) / 2
}

func fmtDur(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// fmtUsage renders a per-round token + cost suffix appended to the
// "done in Xs" progress line. Cost is omitted when zero (codex critic
// and the e2e mock don't surface it). Format is intentionally compact
// so a 2-fork run still fits one line per round.
func fmtUsage(u agent.TokenUsage, usd float64) string {
	if usd > 0 {
		return fmt.Sprintf("[in=%d out=%d cache_create=%d cache_read=%d cost=$%.4f]",
			u.Input, u.Output, u.CacheCreate, u.CacheRead, usd)
	}
	return fmt.Sprintf("[in=%d out=%d cache_create=%d cache_read=%d]",
		u.Input, u.Output, u.CacheCreate, u.CacheRead)
}

type criticRoundResult struct {
	tokens        int
	usage         agent.TokenUsage
	usd           float64
	priorIDs      []string
	declaredTopic string
	// malformed is set when the reply had no attack document at all.
	malformed bool
}

func (e *Engine) criticRound(ctx context.Context, cri agent.Critic, a critic.Aspect, forkIdx, round int, priorIDs []string) (criticRoundResult, critic.ParseStats, error) {
	in := agent.CriticInput{
		Aspect: a, CriticIndex: forkIdx, Round: round,
		SystemPrompt: critic.Assemble(a, forkIdx, round, ""),
		TaskContext:  e.TaskContext, DiffPatch: e.DiffPatch,
		Cwd: e.Cwd, Deadline: 5 * time.Minute,
	}
	// R3 and later: hand the critic absolute paths to the previous critic
	// round (r-2) and the proposer's defense (r-1). Without these the
	// system prompt promises "the proposer's prior responses (referenced
	// by file)" but no file is referenced, so the agent reads the same
	// diff/task as R1 and follows the "nothing new -> emit empty doc"
	// directive. Spec 19 §"R3..R(max)".
	if round >= 3 {
		priorCritic := round - 2
		priorProposer := round - 1
		forkRel := filepath.Join("forks", fmt.Sprintf("critic-%d", forkIdx), "rounds")
		in.PriorRoundFiles = []agent.RoundFileRef{
			{
				Path:  e.Sess.Path(filepath.Join(forkRel, fmt.Sprintf("r%d-critic.md", priorCritic))),
				Round: priorCritic, Role: "critic",
			},
			{
				Path:  e.Sess.Path(filepath.Join(forkRel, fmt.Sprintf("r%d-proposer.md", priorProposer))),
				Round: priorProposer, Role: "proposer",
			},
		}
	}
	res, err := cri.Round(ctx, in)
	if err != nil {
		return criticRoundResult{}, critic.ParseStats{}, err
	}
	declared := critic.ExtractDeclaredAspect(res.Markdown)
	expected := a.Name
	if expected == "" || expected == "auto" {
		expected = declared
	}
	tokens := res.Tokens
	if tokens == 0 {
		tokens = EstimateTokens(in.SystemPrompt + res.Markdown)
	}
	roundRel := filepath.Join("forks", fmt.Sprintf("critic-%d", forkIdx), "rounds", fmt.Sprintf("r%d-critic.md", round))
	attacks, stats, err := critic.Parse(res.Markdown, expected, forkIdx, round, priorIDs, critic.ParseOption{AllowStyleAttacks: e.AllowStyleAttacks})
	if err != nil {
		// The reply is not an attack document. Keep it verbatim as the
		// round file so the proposer's pointer and a reader of the session
		// still find something, and report the round as malformed; the
		// loop decides whether this is the second one in a row.
		if werr := state.WriteRound(e.Sess, forkIdx, round, state.RoleCritic, []byte(res.Markdown)); werr != nil {
			return criticRoundResult{}, stats, werr
		}
		if terr := e.appendCriticTranscript(forkIdx, round, roundRel, res.Duration); terr != nil {
			return criticRoundResult{}, stats, terr
		}
		return criticRoundResult{
			tokens: tokens, usage: res.Usage, usd: res.USD, declaredTopic: declared,
			priorIDs: priorIDs, malformed: true,
		}, stats, nil
	}
	renderTopic := expected
	if renderTopic == "" {
		renderTopic = "auto"
	}
	rendered := critic.Render(forkIdx, round, renderTopic, attacks)
	if err := state.WriteRound(e.Sess, forkIdx, round, state.RoleCritic, rendered); err != nil {
		return criticRoundResult{}, stats, err
	}
	for _, at := range attacks {
		st := ledger.StatusOpen
		if at.Disposition == critic.DispWithdraw {
			st = ledger.StatusWithdrawn
		}
		ri := at.RoundIntroduced
		if err := ledger.Append(e.Sess, ledger.Record{
			AttackID: at.AttackID, CriticIndex: forkIdx, Aspect: expected,
			RoundIntroduced:   ifNonZero(ri),
			Location:          at.Location,
			Claim:             at.Claim,
			ExpectedViolation: at.ExpectedViolation,
			Reproduction:      at.Reproduction,
			RoundLastTouched:  round,
			Status:            st,
			ReAttacked:        at.Disposition == critic.DispReAttack,
		}); err != nil {
			return criticRoundResult{}, stats, fmt.Errorf("record %s: %w", at.AttackID, err)
		}
	}
	if err := e.appendCriticTranscript(forkIdx, round, roundRel, res.Duration); err != nil {
		return criticRoundResult{}, stats, err
	}
	usage := res.Usage
	// Compute new priorIDs as the union of priorIDs + new ids (excl. withdrawals).
	idSet := map[string]bool{}
	for _, id := range priorIDs {
		idSet[id] = true
	}
	for _, at := range attacks {
		if at.Disposition != critic.DispWithdraw {
			idSet[at.AttackID] = true
		} else {
			delete(idSet, at.AttackID)
		}
	}
	out := slices.Collect(maps.Keys(idSet))
	return criticRoundResult{tokens: tokens, usage: usage, usd: res.USD, priorIDs: out, declaredTopic: declared}, stats, nil
}

func (e *Engine) appendCriticTranscript(forkIdx, round int, rel string, d time.Duration) error {
	if err := state.AppendTranscript(e.Sess, &state.TranscriptRecord{
		TS: time.Now().UTC(), Fork: forkIdx, Round: round, Role: "critic",
		Path: rel, MS: int(d.Milliseconds()),
	}); err != nil {
		return fmt.Errorf("append transcript: %w", err)
	}
	return nil
}

func ifNonZero(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

// updateLedgerFromDefense records the proposer's concessions and rebuttals.
// A defense only counts for an attack this fork's critic introduced: an id no
// critic raised, or one raised by another fork, is returned in ignored and
// leaves the ledger alone.
func updateLedgerFromDefense(sess *state.Session, forkIdx int, response string, changed []string, round int) (conceded, rebutted int, ignored []string, err error) {
	matches := defenseLineRE.FindAllStringSubmatch(response, -1)
	if len(matches) == 0 {
		return 0, 0, nil, nil
	}
	known, err := ledger.Aggregate(sess)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("read ledger for defense: %w", err)
	}
	for _, m := range matches {
		verb, id := strings.ToLower(m[1]), m[2]
		if verb == "push-back" {
			// A push-back leaves the attack open; the loop keeps no count of them.
			continue
		}
		if cur, ok := known[id]; !ok || cur.CriticIndex != forkIdx {
			ignored = append(ignored, id)
			continue
		}
		st := ledger.StatusRebutted
		if verb == "concede" {
			st = ledger.StatusConceded
			conceded++
		} else {
			rebutted++
		}
		rec := ledger.Record{
			AttackID: id, RoundLastTouched: round, Status: st,
		}
		if st == ledger.StatusConceded {
			rec.ConcessionFiles = append([]string(nil), changed...)
		}
		if err := ledger.Append(sess, rec); err != nil {
			return conceded, rebutted, ignored, fmt.Errorf("record defense of %s: %w", id, err)
		}
	}
	return conceded, rebutted, ignored, nil
}

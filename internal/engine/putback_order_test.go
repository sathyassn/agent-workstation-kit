package engine_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

// These tests use the real agent-settings unit, because its order of writing
// carries a promise: the stored answer "a person" never stands beside a mode for
// agents that the kit wrote. A put-back has to keep it too.

// loginWorld is an account whose agent programs ask.
type loginWorld struct {
	*placementWorld
	answer string
}

const claudeSettings = ".claude/settings.json"

// grokAlwaysApprove is the other mode for agents of Grok, which a person can choose
// with the answer "agents only". The check knows it beside the default one.
const (
	grokAlwaysApprove = `permission_mode = "always-approve"`
	grokConfig        = ".grok/config.toml"
	// answerPerson is the line of the answer "person". The head of every answer
	// file names both answers, so a test looks for this line.
	answerPerson = `login_used_by = "person"`
)

// modesForAgents are the texts of the default modes that the kit writes for agents.
func modesForAgents() map[string]string {
	return map[string]string{
		claudeSettings:                          "bypassPermissions",
		".codex/config.toml":                    `approval_policy = "never"`,
		grokConfig:                              `permission_mode = "auto"`,
		".gemini/antigravity-cli/settings.json": `"agentMode": "auto"`,
	}
}

func newLoginWorld(t *testing.T) *loginWorld {
	t.Helper()
	w := &loginWorld{placementWorld: newPlacementWorld(t)}
	w.answer = w.path("login.toml")
	for name := range modesForAgents() {
		if err := os.MkdirAll(filepath.Dir(w.path(name)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w.write(t, claudeSettings, "{\"permissions\": {\"defaultMode\": \"plan\"}}\n")
	return w
}

// earlier is what the command gives to the unit.
func (w *loginWorld) earlier(t *testing.T) (login []agentsettings.Step, since map[string][]agentsettings.Step) {
	t.Helper()
	h, err := engine.ReadHistory(t.Context(), w.journal, engine.JournalAccess{Inspector: w.table.Inspector(w.table.Spawn()), Answer: answerFile()})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]agentsettings.Step{}
	for path, steps := range h.Files {
		for _, s := range steps {
			if path != w.answer {
				files[path] = append(files[path], agentsettings.Step(s))
			} else if !s.Behind {
				login = append(login, agentsettings.Step(s))
			}
		}
	}
	return login, agentsettings.SinceAgentsOnly(login, w.stored(t), files)
}

// answerFile is what the command gives to the engine.
func answerFile() *engine.AnswerFile {
	return &engine.AnswerFile{
		Name: "login.toml", Against: agentsettings.StandsAgainst, Needed: agentsettings.NeedsAnswer,
		HeldReason: agentsettings.HeldReason, HeldAnswerReason: agentsettings.HeldAnswerReason,
		Settle: "Settle it with `wskit agent-settings apply --login-used-by person --apply`.",
		SettleFor: func(savedAnswer []byte) string {
			if l, err := agentsettings.ReadLoginFile(savedAnswer); err == nil {
				return "To return to the saved answer, run `wskit agent-settings apply --login-used-by " + l.String() + " --apply`."
			}
			return "Settle it with `wskit agent-settings apply --login-used-by person --apply`."
		},
	}
}

func (w *loginWorld) stored(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(w.answer)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return data
}

// failing is a unit whose check fails, so that the engine puts the run back.
type failing struct{ contract.Unit }

func (f failing) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: f.ID(), Outcome: contract.OutcomeFailed}, nil
}

// withoutAnswer sets the programs up as for a person, and stores no answer.
func (w *loginWorld) withoutAnswer(t *testing.T) {
	t.Helper()
	if err := w.applyAs(t, w.open(t), agentsettings.LoginPerson, func(u contract.Unit) contract.Unit { return u }); err != nil {
		t.Fatal(err)
	}
}

func (w *loginWorld) answerWith(t *testing.T, e *engine.Engine, l agentsettings.Login, fail bool) error {
	t.Helper()
	wrap := func(u contract.Unit) contract.Unit { return u }
	if fail {
		wrap = func(u contract.Unit) contract.Unit { return failing{u} }
	}
	return w.applyAs(t, e, l, wrap, agentsettings.WithLoginFile(w.answer))
}

func (w *loginWorld) applyAs(t *testing.T, e *engine.Engine, l agentsettings.Login, wrap func(contract.Unit) contract.Unit, options ...agentsettings.Option) error {
	t.Helper()
	host, err := agentsettings.NewOSHost(agentsettings.WithOS(runtime.GOOS), agentsettings.WithHomes(agentsettings.DefaultHomes(w.home)))
	if err != nil {
		t.Fatal(err)
	}
	_, earlier := w.earlier(t)
	u := wrap(agentsettings.New(host, append(options, agentsettings.WithEarlier(earlier))...))
	p, err := e.Plan(t.Context(), u, contract.Inputs{Config: map[contract.ConfigKey]string{agentsettings.ConfigKeyLogin: l.String()}})
	if err != nil {
		t.Fatal(err)
	}
	return e.Apply(t.Context(), u, p)
}

// watched runs do in a process of its own and calls after when a file is written.
func (w *loginWorld) watched(t *testing.T, after func(), do func(e *engine.Engine) error) error {
	t.Helper()
	self := w.table.Spawn()
	defer w.table.Kill(self)
	e, _ := w.engine(t, w.options, func(o *engine.Options) {
		o.Inspector, o.Answer = w.table.Inspector(self), answerFile()
		engine.SetAfterWriteForTest(o, after)
	})
	return do(e)
}

// moment is everything on the disk of the account after one write: what a power
// cut directly after it leaves.
type moment map[string]saved

type saved struct {
	mode     fs.FileMode
	uid, gid int
	data     []byte
}

func (w *loginWorld) moment(t *testing.T) moment {
	t.Helper()
	m := moment{}
	if err := filepath.WalkDir(w.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == w.dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		s := saved{mode: info.Mode(), uid: int(st.Uid), gid: int(st.Gid)}
		if !d.IsDir() {
			s.data, err = os.ReadFile(path) //nolint:gosec // the test's own folder
		}
		m[path] = s
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return m
}

// goTo brings the account to a moment. The process of that time is gone.
func (w *loginWorld) goTo(t *testing.T, m moment) {
	t.Helper()
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(w.dir, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	paths := make([]string, 0, len(m))
	for path := range m {
		paths = append(paths, path)
	}
	slices.Sort(paths) // a folder comes before its files
	for _, path := range paths {
		s := m[path]
		if s.mode.IsDir() {
			err = os.Mkdir(path, s.mode.Perm())
		} else {
			err = os.WriteFile(path, s.data, s.mode.Perm())
		}
		// On macOS a new file has the group of its folder.
		if err = errors.Join(err, os.Lchown(path, s.uid, s.gid)); err != nil {
			t.Fatal(err)
		}
	}
}

// check fails when a program has the mode for agents, and the stored answer is "a
// person" or missing.
func (w *loginWorld) check(t *testing.T, when string) {
	t.Helper()
	l, err := agentsettings.ReadLoginFile(w.stored(t))
	if err == nil && l == agentsettings.LoginAgentsOnly {
		return
	}
	for name, mode := range modesForAgents() {
		data, err := os.ReadFile(w.path(name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		modes := []string{mode}
		if name == grokConfig {
			modes = append(modes, grokAlwaysApprove)
		}
		for _, m := range modes {
			if strings.Contains(string(data), m) {
				t.Errorf("%s: %s holds %s beside the answer %q", when, name, m, l)
			}
		}
	}
}

// putBackWatched puts the open run back and looks after every write. It returns
// the files that the put-back named.
func (w *loginWorld) putBackWatched(t *testing.T, when string, after func()) (named []string) {
	t.Helper()
	return w.putBack(t, when, func() { w.check(t, when) }, after)
}

// putBack calls look after every write and at the end, and after only after a write.
func (w *loginWorld) putBack(t *testing.T, when string, look, after func()) (named []string) {
	t.Helper()
	err := w.watched(t, func() { look(); after() }, func(e *engine.Engine) error {
		p, err := e.PlanPutBack(t.Context())
		if err != nil {
			return err
		}
		for _, target := range p.Targets {
			if target.Effect == engine.EffectLeave {
				named = append(named, target.Target)
			}
		}
		_, err = e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
		return err
	})
	var changed *engine.ChangedError
	if err != nil && !errors.As(err, &changed) {
		t.Fatalf("%s: %v", when, err)
	}
	if (changed != nil) != (len(named) > 0) {
		t.Errorf("%s: the plan named %v, and the put-back ended with %v", when, named, err)
	}
	look()
	return named
}

// settle answers "a person" when the put-back named a file. No mode for agents is
// left then.
func (w *loginWorld) settle(t *testing.T, when string, named []string) {
	t.Helper()
	if len(named) == 0 {
		return // everything is as before the run
	}
	if login, _ := w.earlier(t); slices.Contains(named, w.answer) && !agentsettings.LeftByLastRun(login, w.stored(t)) {
		// Nothing proves that the run stored this answer. The command asks for this.
		if err := os.Remove(w.answer); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.answerWith(t, w.open(t), agentsettings.LoginPerson, false); err != nil {
		t.Fatalf("%s: the answer afterwards: %v", when, err)
	}
	w.check(t, when+", after the answer")
	if data := readFile(t, w.path(claudeSettings)); !strings.Contains(data, `"plan"`) {
		t.Errorf("%s: the mode of the person is lost: %s", when, data)
	}
}

// answered gives an account whose answer is not to.
func answered(t *testing.T, to agentsettings.Login) *loginWorld {
	t.Helper()
	w := newLoginWorld(t)
	from := agentsettings.LoginPerson
	if to == agentsettings.LoginPerson {
		from = agentsettings.LoginAgentsOnly
	}
	if err := w.answerWith(t, w.open(t), from, false); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestPutBackNeverStoresAPersonBesideAModeForAgents(t *testing.T) {
	t.Parallel()
	for _, to := range agentsettings.AllLogins() {
		t.Run("a cut run, "+to.String(), func(t *testing.T) {
			t.Parallel()
			w := answered(t, to)
			var moments []moment
			if err := w.watched(t, func() { moments = append(moments, w.moment(t)) },
				func(e *engine.Engine) error { return w.answerWith(t, e, to, false) }); err != nil {
				t.Fatal(err)
			}
			if len(moments) < 3*(len(modesForAgents())+1) {
				t.Fatalf("only %d writes", len(moments))
			}
			for n, m := range moments {
				when := fmt.Sprintf("cut after write %d", n+1)
				w.goTo(t, m)
				w.check(t, when)
				w.settle(t, when, w.putBackWatched(t, when, func() {}))
			}
		})
		t.Run("a cut put-back, "+to.String(), func(t *testing.T) {
			t.Parallel()
			w := answered(t, to)
			w.cutOffWhenWritten(t, to)
			var moments []moment
			if named := w.putBackWatched(t, "the first put-back", func() { moments = append(moments, w.moment(t)) }); len(named) > 0 {
				t.Fatalf("the put-back left %v", named)
			}
			if len(moments) < 2*(len(modesForAgents())+1) {
				t.Fatalf("only %d writes", len(moments))
			}
			for n, m := range moments {
				when := fmt.Sprintf("put-back cut after write %d", n+1)
				w.goTo(t, m)
				w.check(t, when)
				w.settle(t, when, w.putBackWatched(t, when, func() {}))
			}
		})
		t.Run("a run that fails, "+to.String(), func(t *testing.T) {
			t.Parallel()
			w := answered(t, to)
			want := w.live(t)
			if err := w.watched(t, func() { w.check(t, "during the run") },
				func(e *engine.Engine) error { return w.answerWith(t, e, to, true) }); err == nil {
				t.Fatal("the run did not fail")
			}
			assertFiles(t, "after the failed run", w.live(t), want)
		})
	}
}

// cutOffWhenWritten ends a run when every file is written and the run is not
// finished.
func (w *loginWorld) cutOffWhenWritten(t *testing.T, to agentsettings.Login) {
	t.Helper()
	var open moment
	if err := w.watched(t, func() {
		if rec := w.record(t); open == nil && rec != nil && rec.Status != engine.StatusIdle && w.allPlaced(t, rec.RunID) {
			open = w.moment(t)
		}
	}, func(e *engine.Engine) error { return w.answerWith(t, e, to, false) }); err != nil || open == nil {
		t.Fatalf("no open run: %v", err)
	}
	w.goTo(t, open)
}

// Claude Code changes its settings file after the kit wrote it for agents. The
// put-back leaves that file. The answer "agents only" then stays too, whatever the
// file says now. Both are named, and the put-back does not succeed.
func TestPutBackKeepsTheAnswerBesideAModeThatStays(t *testing.T) {
	t.Parallel()
	added := func(t *testing.T, w *loginWorld) {
		w.write(t, claudeSettings, strings.Replace(readFile(t, w.path(claudeSettings)), "{", `{"added": 1,`, 1))
	}
	asks := func(t *testing.T, w *loginWorld) {
		w.write(t, claudeSettings, `{"added": 1, "permissions": {"defaultMode": "plan"}}`)
	}
	for name, tc := range map[string]struct {
		edit   func(t *testing.T, w *loginWorld)
		during bool // the put-back has begun
		want   agentsettings.Login
	}{
		"changed before":            {added, false, agentsettings.LoginAgentsOnly},
		"changed meanwhile":         {added, true, agentsettings.LoginAgentsOnly},
		"with a mode that asks":     {asks, false, agentsettings.LoginAgentsOnly},
		"a mode that asks, by then": {asks, true, agentsettings.LoginAgentsOnly},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := answered(t, agentsettings.LoginAgentsOnly)
			before := w.live(t)
			w.cutOffWhenWritten(t, agentsettings.LoginAgentsOnly)
			edit := func() {
				if tc.edit != nil {
					tc.edit(t, w)
				}
				tc.edit = nil
			}
			if !tc.during {
				edit()
			}
			err := w.watched(t, func() { w.check(t, name) }, func(e *engine.Engine) error {
				p, err := e.PlanPutBack(t.Context())
				if err != nil {
					return err
				}
				engine.SetEngineAfterWriteForTest(e, func() { edit(); w.check(t, name) })
				_, err = e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
				return err
			})
			w.wantLeft(t, name, err, before, tc.want)
			if data := readFile(t, w.path(claudeSettings)); !strings.Contains(data, `"plan"`) || !strings.Contains(data, "added") {
				t.Errorf("after the answer %q: %s", agentsettings.LoginPerson, data)
			}
		})
	}
	t.Run("the run itself fails", func(t *testing.T) {
		t.Parallel()
		w := answered(t, agentsettings.LoginAgentsOnly)
		before := w.live(t)
		err := w.watched(t, func() { w.check(t, "during the run") }, func(e *engine.Engine) error {
			return w.applyAs(t, e, agentsettings.LoginAgentsOnly, func(u contract.Unit) contract.Unit {
				return meanwhile{failing{u}, func() { added(t, w) }}
			}, agentsettings.WithLoginFile(w.answer))
		})
		w.wantLeft(t, "a failed run", err, before, agentsettings.LoginAgentsOnly)
	})
}

// The settings file of agy had no mode before the run. agy then drops the mode for
// agents from its file and still runs with it. The file looks as if nothing
// happened, so only the run itself tells that the answer has to stay.
func TestPutBackKeepsTheAnswerWhenAgyDropsItsMode(t *testing.T) {
	t.Parallel()
	const agySettings = ".gemini/antigravity-cli/settings.json"
	drops := func(t *testing.T, w *loginWorld) { w.write(t, agySettings, `{"added": 1}`) }
	for name, putBack := range map[string]func(t *testing.T, w *loginWorld) error{
		"a cut run": func(t *testing.T, w *loginWorld) error {
			w.cutOffWhenWritten(t, agentsettings.LoginAgentsOnly)
			drops(t, w)
			return w.watched(t, func() {}, func(e *engine.Engine) error {
				p, err := e.PlanPutBack(t.Context())
				if err != nil {
					return err
				}
				_, err = e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
				return err
			})
		},
		"a run that fails": func(t *testing.T, w *loginWorld) error {
			return w.watched(t, func() {}, func(e *engine.Engine) error {
				return w.applyAs(t, e, agentsettings.LoginAgentsOnly, func(u contract.Unit) contract.Unit {
					return meanwhile{failing{u}, func() { drops(t, w) }}
				}, agentsettings.WithLoginFile(w.answer))
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newLoginWorld(t)
			w.write(t, agySettings, `{"mine": 1}`)
			err := putBack(t, w)
			if err == nil || !strings.Contains(err.Error(), w.path(agySettings)) || !strings.Contains(err.Error(), w.answer) {
				t.Errorf("the put-back does not name both files: %v", err)
			}
			if l, readErr := agentsettings.ReadLoginFile(w.stored(t)); readErr != nil || l != agentsettings.LoginAgentsOnly {
				t.Errorf("the stored answer is %q, %v", l, readErr)
			}
			if data := readFile(t, w.path(claudeSettings)); !strings.Contains(data, `"plan"`) {
				t.Errorf("Claude Code did not go back: %s", data)
			}
			w.settle(t, name, []string{w.path(agySettings)})
			if data := readFile(t, w.path(agySettings)); !strings.Contains(data, `"agentMode": ""`) || !strings.Contains(data, "added") {
				t.Errorf("after the answer %q: %s", agentsettings.LoginPerson, data)
			}
		})
	}
}

// meanwhile is a unit during whose check a program writes its file.
type meanwhile struct {
	contract.Unit
	program func()
}

func (m meanwhile) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	m.program()
	return m.Unit.Verify(ctx, p) //nolint:wrapcheck // the unit itself
}

// wantLeft checks a put-back that left the file of Claude Code, and then answers
// "a person".
func (w *loginWorld) wantLeft(t *testing.T, when string, err error, before map[string]string, want agentsettings.Login) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: the put-back succeeded", when)
	}
	text := err.Error()
	kept := want == agentsettings.LoginAgentsOnly
	if !strings.Contains(text, w.path(claudeSettings)) || strings.Contains(text, w.answer) != kept || strings.Contains(text, answerFile().Settle) != kept {
		t.Errorf("%s: the put-back says %q", when, text)
	}
	if strings.Contains(text, "rm '"+w.answer) || strings.Contains(text, "rm -f '"+w.answer) {
		t.Errorf("%s: the put-back offers to take the answer away: %q", when, text)
	}
	if l, readErr := agentsettings.ReadLoginFile(w.stored(t)); readErr != nil || l != want {
		t.Errorf("%s: the stored answer is %q, %v; want %q", when, l, readErr, want)
	}
	for name := range modesForAgents() {
		if got := w.live(t)[name]; name != claudeSettings && got != before[name] {
			t.Errorf("%s: %s did not go back: %s", when, name, got)
		}
	}
	w.check(t, when)
	w.settle(t, when, []string{w.path(claudeSettings)})
}

// The first run set the programs up without an answer, and a later one stored
// "agents only". The undo returns every program first and takes the answer away
// last, wherever it is cut off, and its own put-back keeps that too.
func TestUndoOfTwoRunsTakesTheAnswerAwayLast(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t)
	original := w.live(t)
	w.withoutAnswer(t)
	if err := w.answerWith(t, w.open(t), agentsettings.LoginAgentsOnly, false); err != nil {
		t.Fatal(err)
	}
	undo := func(when string, after func()) {
		t.Helper()
		if err := w.watched(t, func() { w.check(t, when); after() }, func(e *engine.Engine) error {
			_, err := undoWith(t, e)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		assertFiles(t, when, w.live(t), original)
	}
	var moments []moment
	undo("the undo", func() { moments = append(moments, w.moment(t)) })
	if len(moments) < 3*(len(modesForAgents())+1) {
		t.Fatalf("only %d writes", len(moments))
	}
	for n, m := range moments {
		when := fmt.Sprintf("undo cut after write %d", n+1)
		w.goTo(t, m)
		w.check(t, when)
		if named := w.putBackWatched(t, when, func() {}); len(named) == 0 {
			undo(when+", and again", func() {})
		}
	}
}

// The file with the answer "agents only" is gone. The next run takes the modes
// for agents out and stores no answer. Its put-back finds no answer in the run.
// That counts as "a person", so it brings no mode for agents back.
func TestPutBackOfARunWithoutAnAnswerBringsNoModeForAgentsBack(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t)
	if err := w.answerWith(t, w.open(t), agentsettings.LoginAgentsOnly, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(w.answer); err != nil {
		t.Fatal(err)
	}
	start := w.moment(t)
	forAgents := func() (out []string) {
		live := w.live(t)
		for name, mode := range modesForAgents() {
			if strings.Contains(live[name], mode) {
				out = append(out, name)
			}
		}
		return out
	}
	if n := len(forAgents()); n != len(modesForAgents()) {
		t.Fatalf("%d programs have the mode for agents", n)
	}
	var moments []moment
	if err := w.watched(t, func() { moments = append(moments, w.moment(t)) }, func(e *engine.Engine) error {
		return w.applyAs(t, e, agentsettings.LoginPerson, func(u contract.Unit) contract.Unit { return u })
	}); err != nil {
		t.Fatal(err)
	}
	if n := forAgents(); len(n) > 0 {
		t.Fatalf("the run left the mode for agents in %v", n)
	}
	for n, m := range moments {
		when := fmt.Sprintf("cut after write %d", n+1)
		w.goTo(t, m)
		had := forAgents()
		receipts, err := os.ReadDir(filepath.Join(w.journal, "receipts"))
		if err != nil {
			t.Fatal(err)
		}
		open := len(receipts) == 1 // only the first run has finished
		look := func() {
			for _, name := range forAgents() {
				if !slices.Contains(had, name) {
					t.Errorf("%s: the put-back brought the mode for agents back into %s", when, name)
				}
			}
		}
		named := w.putBack(t, when, look, func() {})
		if open && len(had) < len(modesForAgents()) && len(named) == 0 {
			t.Errorf("%s: the put-back named no file", when)
		}
		w.settle(t, when, named)
	}
	w.goTo(t, start)
	err := w.watched(t, func() {}, func(e *engine.Engine) error {
		return w.applyAs(t, e, agentsettings.LoginPerson, func(u contract.Unit) contract.Unit { return failing{u} })
	})
	if n := forAgents(); err == nil || len(n) > 0 {
		t.Fatalf("a failed run: %v, the mode for agents is in %v", err, n)
	}
	for name := range modesForAgents() {
		if !strings.Contains(err.Error(), w.path(name)) {
			t.Errorf("a failed run does not name %s: %v", name, err)
		}
	}
	if !strings.Contains(err.Error(), answerFile().Settle) {
		t.Errorf("a failed run does not say how to settle it: %v", err)
	}
}

// allPlaced reports whether the run noted all five files as finished.
func (w *loginWorld) allPlaced(t *testing.T, id contract.RunID) bool {
	t.Helper()
	if _, err := os.Stat(w.afterPath(id)); err != nil {
		return false
	}
	placed := 0
	for _, f := range w.after(t, id).Files {
		if f.Placed {
			placed++
		}
	}
	return placed == len(modesForAgents())+1
}

// A saved Grok file with always-approve and no login answer must be held back
// on recovery so always-approve is never restored into a person's login, both
// without a login file in the manifest and when an explicit person-mode apply
// is cut between writing Grok and writing the login answer.
func TestStandsAgainstGrokAlwaysApprove(t *testing.T) {
	t.Parallel()
	for name, withAnswer := range map[string]bool{
		"without answer entry in manifest":              false,
		"explicit person apply cut before answer write": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newLoginWorld(t)
			grokPath := w.path(".grok/config.toml")
			// Apply agents-only with grok_mode = "always-approve".
			if err := w.watched(t, func() {}, func(e *engine.Engine) error {
				host, err := agentsettings.NewOSHost(agentsettings.WithOS(runtime.GOOS), agentsettings.WithHomes(agentsettings.DefaultHomes(w.home)))
				if err != nil {
					t.Fatal(err)
				}
				u := agentsettings.New(host, agentsettings.WithLoginFile(w.answer))
				p, err := e.Plan(t.Context(), u, contract.Inputs{Config: map[contract.ConfigKey]string{
					agentsettings.ConfigKeyLogin:    agentsettings.LoginAgentsOnly.String(),
					agentsettings.ConfigKeyGrokMode: "always-approve",
				}})
				if err != nil {
					t.Fatal(err)
				}
				return e.Apply(t.Context(), u, p)
			}); err != nil {
				t.Fatal(err)
			}
			if data := readFile(t, grokPath); !strings.Contains(data, `"always-approve"`) {
				t.Fatalf("grok after agents-only = %q", data)
			}
			if err := os.Remove(w.answer); err != nil {
				t.Fatal(err)
			}
			var opts []agentsettings.Option
			if withAnswer {
				opts = append(opts, agentsettings.WithLoginFile(w.answer))
			}
			var moments []moment
			if err := w.watched(t, func() { moments = append(moments, w.moment(t)) }, func(e *engine.Engine) error {
				return w.applyAs(t, e, agentsettings.LoginPerson, func(u contract.Unit) contract.Unit { return u }, opts...)
			}); err != nil {
				t.Fatal(err)
			}
			// Pick the moment right after Grok was written to "ask" and before the answer file exists.
			checked := 0
			for _, m := range moments {
				if !strings.Contains(string(m[grokPath].data), `"ask"`) {
					continue
				}
				_, answerPresent := m[w.answer]
				if withAnswer && answerPresent {
					continue
				}
				w.goTo(t, m)
				// Manual recovery (shipped resume) must not offer a command or backup
				// that restores Grok's always-approve mode, and must explain why.
				ir, found, irErr := engine.ReadInterruptedRun(t.Context(), w.journal, engine.JournalAccess{
					Inspector: w.table.Inspector(w.table.Spawn()),
					Answer:    answerFile(),
				})
				if irErr != nil || !found {
					t.Fatalf("ReadInterruptedRun = (%+v, %v, %v)", ir, found, irErr)
				}
				var manualGrok *engine.RecoveryTarget
				for i := range ir.Targets {
					if ir.Targets[i].Target == grokPath {
						tc := ir.Targets[i]
						manualGrok = &tc
					}
				}
				if manualGrok == nil || manualGrok.Command != "" || manualGrok.Saved != "" ||
					!strings.Contains(manualGrok.Reason, "always-approve") || !strings.Contains(manualGrok.Reason, "not restored") {
					t.Fatalf("manual recovery target for grok = %+v, want no command/backup and always-approve refusal", manualGrok)
				}
				var grokTarget *engine.RecoveryTarget
				err := w.watched(t, func() {}, func(e *engine.Engine) error {
					p, err := e.PlanPutBack(t.Context())
					if err != nil {
						return err
					}
					for i := range p.Targets {
						if p.Targets[i].Target == grokPath {
							tc := p.Targets[i]
							grokTarget = &tc
						}
					}
					_, err = e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
					return err
				})
				var changed *engine.ChangedError
				if err == nil || !errors.As(err, &changed) {
					t.Fatalf("PutBack err = %v, want *engine.ChangedError", err)
				}
				if grokTarget == nil || grokTarget.Effect != engine.EffectLeave || !strings.Contains(grokTarget.Reason, "always-approve") {
					t.Fatalf("grok recovery target = %+v, want EffectLeave naming always-approve", grokTarget)
				}
				if data := readFile(t, grokPath); strings.Contains(data, `"always-approve"`) {
					t.Fatalf("grok was restored to always-approve:\n%s", data)
				}
				checked++
				break
			}
			if checked == 0 {
				t.Fatal("no cut moment captured after Grok was switched to ask before answer write")
			}
		})
	}
}

// Switching from agents-only (with Grok always-approve) to person and cutting
// after both login.toml and Grok were updated: the saved answer is agents-only, so
// recovery does not hold Grok's saved mode back and prints no settle command. The
// resume leaves the answer and the mode together, never a mode for agents beside
// the answer "person".
func TestRecoveryBringsAnswerAndGrokBackTogether(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t)
	grokPath := w.path(".grok/config.toml")
	if err := w.watched(t, func() {}, func(e *engine.Engine) error {
		host, err := agentsettings.NewOSHost(agentsettings.WithOS(runtime.GOOS), agentsettings.WithHomes(agentsettings.DefaultHomes(w.home)))
		if err != nil {
			t.Fatal(err)
		}
		u := agentsettings.New(host, agentsettings.WithLoginFile(w.answer))
		p, err := e.Plan(t.Context(), u, contract.Inputs{Config: map[contract.ConfigKey]string{
			agentsettings.ConfigKeyLogin:    agentsettings.LoginAgentsOnly.String(),
			agentsettings.ConfigKeyGrokMode: "always-approve",
		}})
		if err != nil {
			t.Fatal(err)
		}
		return e.Apply(t.Context(), u, p)
	}); err != nil {
		t.Fatal(err)
	}
	chosen := w.moment(t)

	var moments []moment
	if err := w.watched(t, func() { moments = append(moments, w.moment(t)) }, func(e *engine.Engine) error {
		return w.applyAs(t, e, agentsettings.LoginPerson, func(u contract.Unit) contract.Unit { return u }, agentsettings.WithLoginFile(w.answer))
	}); err != nil {
		t.Fatal(err)
	}
	checked := 0
	// Every moment of the open run after both writes.
	for _, m := range moments {
		ans, okAns := m[w.answer]
		grok, okGrok := m[grokPath]
		if !okAns || !okGrok || !strings.Contains(string(ans.data), answerPerson) || !strings.Contains(string(grok.data), `"ask"`) {
			continue
		}
		w.goTo(t, m)
		ir, found, err := engine.ReadInterruptedRun(t.Context(), w.journal, engine.JournalAccess{
			Inspector: w.table.Inspector(w.table.Spawn()),
			Answer:    answerFile(),
		})
		if err != nil {
			t.Fatalf("ReadInterruptedRun = (%+v, %v)", ir, err)
		}
		if !found || ir.Finished {
			continue // the run had closed, or had only its record left to close
		}
		answerAt := slices.IndexFunc(ir.Targets, func(r engine.RecoveryTarget) bool { return r.Target == w.answer })
		grokAt := slices.IndexFunc(ir.Targets, func(r engine.RecoveryTarget) bool { return r.Target == grokPath })
		// Both differ from their saved copies, so both are named: the answer
		// first, the mode after it.
		if answerAt < 0 || grokAt < 0 || answerAt > grokAt {
			t.Fatalf("answer at %d, grok at %d in %+v, want both, the answer first", answerAt, grokAt, ir.Targets)
		}
		// Neither file is held back, and no settle command is printed for them.
		for _, got := range []engine.RecoveryTarget{ir.Targets[answerAt], ir.Targets[grokAt]} {
			if got.Effect == engine.EffectLeave || got.Saved == "" || got.ByHand == "" || strings.Contains(got.Reason, "--login-used-by") {
				t.Fatalf("target = %+v, want it to come back with the other", got)
			}
		}
		// Resume: after every write and at the end no mode for agents stands beside the
		// answer "person" (putBackWatched checks it). At the end both are as saved.
		when := fmt.Sprintf("resume at moment %d", checked)
		named := w.putBackWatched(t, when, func() {})
		if slices.Contains(named, w.answer) {
			// Cut while the answer was written: the kit cannot tell whether somebody
			// changed it since, so it stays, and Grok's mode stays with it.
			if !slices.Contains(named, grokPath) {
				t.Fatalf("%s left the answer but not Grok's mode: %v", when, named)
			}
			continue
		}
		if len(named) != 0 {
			t.Fatalf("%s left %v", when, named)
		}
		if ans, grok := readFile(t, w.answer), readFile(t, grokPath); ans != string(chosen[w.answer].data) || grok != string(chosen[grokPath].data) {
			t.Errorf("%s: the answer and Grok's mode are not as saved:\n%s\n%s", when, ans, grok)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no cut moment captured after both login.toml and Grok were written to person/ask")
	}
}

// applyAgentsOnly stores the answer "agents only" with Grok's mode always-approve.
func (w *loginWorld) applyAgentsOnly(t *testing.T, e *engine.Engine) error {
	t.Helper()
	host, err := agentsettings.NewOSHost(agentsettings.WithOS(runtime.GOOS), agentsettings.WithHomes(agentsettings.DefaultHomes(w.home)))
	if err != nil {
		t.Fatal(err)
	}
	_, earlier := w.earlier(t)
	u := agentsettings.New(host, agentsettings.WithLoginFile(w.answer), agentsettings.WithEarlier(earlier))
	p, err := e.Plan(t.Context(), u, contract.Inputs{Config: map[contract.ConfigKey]string{
		agentsettings.ConfigKeyLogin:    agentsettings.LoginAgentsOnly.String(),
		agentsettings.ConfigKeyGrokMode: "always-approve",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return e.Apply(t.Context(), u, p)
}

// In both directions, wherever the change of the answer is cut off, the way back
// never gives the account more rights than the stricter of the two states: no
// answer "a person" stands beside a mode for agents. That holds after each single
// step by hand, in the order that the kit names them, and after each write of the
// automatic way back.
func TestTheWayBackKeepsTheStricterRightsAtEveryStep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before, run func(*testing.T, *loginWorld, *engine.Engine) error
	}{
		"from agents only to a person": {
			before: func(t *testing.T, w *loginWorld, e *engine.Engine) error { return w.applyAgentsOnly(t, e) },
			run: func(t *testing.T, w *loginWorld, e *engine.Engine) error {
				return w.applyAs(t, e, agentsettings.LoginPerson, func(u contract.Unit) contract.Unit { return u }, agentsettings.WithLoginFile(w.answer))
			},
		},
		"from a person to agents only": {
			before: func(t *testing.T, w *loginWorld, e *engine.Engine) error {
				return w.answerWith(t, e, agentsettings.LoginPerson, false)
			},
			run: func(t *testing.T, w *loginWorld, e *engine.Engine) error { return w.applyAgentsOnly(t, e) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newLoginWorld(t)
			if err := w.watched(t, func() {}, func(e *engine.Engine) error { return tc.before(t, w, e) }); err != nil {
				t.Fatal(err)
			}
			var moments []moment
			if err := w.watched(t, func() { moments = append(moments, w.moment(t)) }, func(e *engine.Engine) error { return tc.run(t, w, e) }); err != nil {
				t.Fatal(err)
			}
			steps := 0
			for i, m := range moments {
				w.goTo(t, m)
				ir, found, err := engine.ReadInterruptedRun(t.Context(), w.journal, engine.JournalAccess{
					Inspector: w.table.Inspector(w.table.Spawn()),
					Answer:    answerFile(),
				})
				if err != nil {
					t.Fatalf("moment %d: ReadInterruptedRun = %v", i, err)
				}
				if !found || ir.Finished {
					continue
				}
				// By hand: each step that the kit names, one after the other.
				for j, target := range ir.Targets {
					if target.Effect == engine.EffectLeave || target.ByHand == "" {
						continue
					}
					doByHand(t, target.ByHand, "")
					w.check(t, fmt.Sprintf("moment %d, after step %d (%s)", i, j+1, target.Target))
					steps++
				}
				// The automatic way back, from the same moment.
				w.goTo(t, m)
				w.putBackWatched(t, fmt.Sprintf("moment %d, put back", i), func() {})
			}
			if steps == 0 {
				t.Fatal("no step by hand was named at any moment")
			}
		})
	}
}

// When the saved answer has no way back, here because the answer file is a link
// now, the steps by hand do not bring back the Grok mode that needs it: the mode
// is held back with its reason, after the answer.
func TestStepsByHandHoldTheModeWhenTheAnswerCannotComeBack(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t)
	grokPath := w.path(".grok/config.toml")
	if err := w.watched(t, func() {}, func(e *engine.Engine) error {
		host, err := agentsettings.NewOSHost(agentsettings.WithOS(runtime.GOOS), agentsettings.WithHomes(agentsettings.DefaultHomes(w.home)))
		if err != nil {
			t.Fatal(err)
		}
		u := agentsettings.New(host, agentsettings.WithLoginFile(w.answer))
		p, err := e.Plan(t.Context(), u, contract.Inputs{Config: map[contract.ConfigKey]string{
			agentsettings.ConfigKeyLogin:    agentsettings.LoginAgentsOnly.String(),
			agentsettings.ConfigKeyGrokMode: "always-approve",
		}})
		if err != nil {
			t.Fatal(err)
		}
		return e.Apply(t.Context(), u, p)
	}); err != nil {
		t.Fatal(err)
	}
	var moments []moment
	if err := w.watched(t, func() { moments = append(moments, w.moment(t)) }, func(e *engine.Engine) error {
		return w.applyAs(t, e, agentsettings.LoginPerson, func(u contract.Unit) contract.Unit { return u }, agentsettings.WithLoginFile(w.answer))
	}); err != nil {
		t.Fatal(err)
	}
	// Somebody puts a link, or a folder, where the answer was.
	for name, put := range map[string]func(t *testing.T, data []byte){
		"a link": func(t *testing.T, data []byte) {
			elsewhere := filepath.Join(t.TempDir(), "login.toml")
			if err := os.WriteFile(elsewhere, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.Remove(w.answer), os.Symlink(elsewhere, w.answer)); err != nil {
				t.Fatal(err)
			}
		},
		"a folder": func(t *testing.T, _ []byte) {
			if err := errors.Join(os.Remove(w.answer), os.Mkdir(w.answer, 0o700)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		checked := 0
		for _, m := range moments {
			ans, okAns := m[w.answer]
			grok, okGrok := m[grokPath]
			if !okAns || !okGrok || !strings.Contains(string(ans.data), answerPerson) || !strings.Contains(string(grok.data), `"ask"`) {
				continue
			}
			w.goTo(t, m)
			put(t, ans.data)
			ir, found, err := engine.ReadInterruptedRun(t.Context(), w.journal, engine.JournalAccess{
				Inspector: w.table.Inspector(w.table.Spawn()),
				Answer:    answerFile(),
			})
			if err != nil {
				t.Fatalf("%s: ReadInterruptedRun = (%+v, %v)", name, ir, err)
			}
			if !found || ir.Finished {
				continue
			}
			answerAt := slices.IndexFunc(ir.Targets, func(r engine.RecoveryTarget) bool { return r.Target == w.answer })
			grokAt := slices.IndexFunc(ir.Targets, func(r engine.RecoveryTarget) bool { return r.Target == grokPath })
			if answerAt < 0 || grokAt < 0 || answerAt > grokAt {
				t.Fatalf("%s: answer at %d, grok at %d in %+v, want both, the answer first", name, answerAt, grokAt, ir.Targets)
			}
			// No step copies into what stands there now.
			if a := ir.Targets[answerAt]; a.Command != "" || strings.Contains(a.ByHand, "Otherwise copy") {
				t.Fatalf("%s: answer target = %+v, want no step to copy", name, a)
			}
			if g := ir.Targets[grokAt]; g.Effect != engine.EffectLeave || g.Saved != "" || g.Command != "" || g.ByHand != "" || !strings.Contains(g.Reason, "cannot be put back") {
				t.Fatalf("%s: grok target = %+v, want it held back with its reason and no step", name, g)
			}
			checked++
		}
		if checked == 0 {
			t.Fatalf("%s: no cut moment captured after both login.toml and Grok were written to person/ask", name)
		}
	}
}

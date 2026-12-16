#!/usr/bin/env python3
"""Grade eval outputs of the hexago-ddd skill with text checks.

Usage: grade.py <iteration-dir> [<module-path-in-outputs> [<fixture-root>]]

  module-path-in-outputs  default modules/facturation
  fixture-root            folder holding the trees rendered by
                          SCAFFOLD_RENDER_TO=<dir> go test ./pkg/scaffold -run TestRenderDump
                          (needed to tell new Test functions from existing ones,
                          to compare // mmw: markers, and to fall back on files
                          the run did not rewrite)

Expects <iteration-dir>/eval-N-name/{with_skill,without_skill}/outputs/, each
holding the files a run would have written, mirroring repository paths, plus
SUMMARY.md (code evals) or ANSWER.md (prose evals), and
<iteration-dir>/eval-N-name/eval_metadata.json with "eval_id" and "fixture".

For every run it moves outputs/ under run-1/ (the layout the skill-creator
aggregator wants), writes ALL_FILES.md so the viewer can show nested files,
and writes grading.json. Evals without a grader function are prose answers:
grade them by hand in <iteration-dir>/manual_grades.json as
{"2/with_skill": [[text, passed, evidence], ...]}.

These are text checks, not a compile. They tell you whether the conventions
were followed, not whether the code builds.
"""
import json
import re
import shutil
import sys
from pathlib import Path

MOD = (sys.argv[2] if len(sys.argv) > 2 else "modules/facturation").rstrip("/")
NAME = Path(MOD).name
INT = f"{MOD}/internal"
FIXROOT = Path(sys.argv[3]) if len(sys.argv) > 3 else None
LANG = {".go": "go", ".proto": "proto", ".sql": "sql", ".yml": "yaml", ".yaml": "yaml", ".md": "markdown"}


class Out:
    def __init__(self, root: Path, fixture: str | None = None):
        self.files = {
            str(p.relative_to(root)): p.read_text(errors="replace")
            for p in root.rglob("*")
            if p.is_file() and p.name != "ALL_FILES.md"
        }
        self.fixture = None
        if FIXROOT and fixture:
            self.fixture = FIXROOT / fixture
            if not self.fixture.is_dir():  # a wrong root would make the fixture checks pass vacuously
                sys.exit(f"fixture folder not found: {self.fixture}")

    def find(self, pattern: str) -> dict[str, str]:
        rx = re.compile(pattern)
        return {k: v for k, v in self.files.items() if rx.search(k)}

    def text(self, pattern: str) -> str:
        return "\n".join(self.find(pattern).values())

    def code(self) -> dict[str, str]:
        return {k: v for k, v in self.files.items() if not k.endswith(".md")}

    def fx(self, rel: str) -> str:
        """Text of a fixture file ('' when no fixture or no such file)."""
        p = self.fixture / rel if self.fixture else None
        return p.read_text(errors="replace") if p and p.is_file() else ""

    def effective(self, rel: str) -> str:
        """The run's version of a file, else the fixture's untouched one."""
        return self.files.get(rel) or self.fx(rel)


def strip_comments(src: str) -> str:
    src = re.sub(r"/\*.*?\*/", "", src, flags=re.S)
    return re.sub(r"(//|--).*", "", src)


def func_body(src: str, signature_rx: str) -> str:
    m = re.search(signature_rx, src)
    if not m:
        return ""
    start = src.find("{", m.end() - 1)
    depth = 0
    for i in range(start, len(src)):
        if src[i] == "{":
            depth += 1
        elif src[i] == "}":
            depth -= 1
            if depth == 0:
                return src[start : i + 1]
    return src[start:]


def check_trun(o: Out):
    """Only Test functions the run added: ones the fixture file already declares are not its doing."""
    tests = o.find(r"_test\.go$")
    if not tests:
        return False, "no test files written"
    bad, checked = [], 0
    for name, src in tests.items():
        existing = set(re.findall(r"^func (Test\w+)\(", o.fx(name), flags=re.M))
        for m in re.finditer(r"^func (Test\w+)\((\w+)\s+\*testing\.T\)", src, flags=re.M):
            if m.group(1) in existing:
                continue
            checked += 1
            if f"{m.group(2)}.Run(" not in func_body(src[m.start() :], r"func Test\w+\(\w+\s+\*testing\.T\)\s*\{"):
                bad.append(f"{Path(name).name}:{m.group(1)}")
    if not checked:
        return False, f"no new Test function found across {len(tests)} test file(s)"
    if bad:
        return False, f"{len(bad)} new test function(s) without t.Run: {', '.join(bad[:5])}"
    return True, f"all {checked} new Test functions across {len(tests)} test file(s) use t.Run"


def check_outbound_imports(o: Out):
    bad = []
    for k, v in o.find(r"adapters/outbound/.*\.go$").items():
        if k.endswith("_test.go"):  # the generated avoir_repository_test.go imports infra/persistence/migrations
            continue
        for imp in re.findall(r'"[^"]*/internal/([^"]+)"', v):
            # the generated repositories also import their own dao packages (boamodel, sqlc)
            if not (imp.startswith("domain") or imp == "application/ports" or "/dao/" in imp):
                bad.append(f"{Path(k).name} imports {imp}")
    return (not bad), ("outbound adapters import only domain and ports" if not bad else "; ".join(bad))


def norm(s: str) -> str:
    return s.replace("_", "").lower()


def three_registrations(o: Out, pkg: str, sentinels: list[str]):
    """Each new sentinel of domain package pkg: a mapper-table entry, whose
    error code is in the proto enum and in the Connect code map. A code the
    run did not touch is read from the fixture (an existing code may be reused)."""
    if not sentinels:
        return False, "no new sentinel error found in the domain package"
    mapper = "\n".join(strip_comments(v) for k, v in o.find(r"inbound/mapper/[^/]+\.go$").items()
                       if not k.endswith("_test.go"))
    enum_src = strip_comments(o.effective(f"contracts/proto/{NAME}/v1/errors.proto"))
    enum = func_body(enum_src, r"enum \w*ErrorCode\s*\{")
    enum_codes = {norm(c) for c in re.findall(r"ERROR_CODE_(\w+)\s*=", enum)}
    connect = strip_comments(o.effective(f"{INT}/adapters/inbound/connect/errors.go"))
    connect_codes = {norm(c) for c in re.findall(r"ErrorCode(\w+)\)\s*:", connect)}
    missing = []
    for s in sentinels:
        m = re.search(rf"\b{re.escape(pkg)}\.{s}\b\s*:\s*([^\n]+)", mapper)
        if not m:
            missing.append(f"{s}: no mapper entry")
            continue
        code = norm(m.group(1).split("ErrorCode")[-1].split("ERROR_CODE_")[-1].strip(" ,}"))
        if code not in enum_codes:
            missing.append(f"{s}: code {code} not in proto enum")
        if code not in connect_codes:
            missing.append(f"{s}: code {code} not in Connect code map")
    return (not missing), ("registered in all three" if not missing else "; ".join(missing))


def three_registrations_multi(o: Out, groups):
    """three_registrations over several (package, sentinels) groups; at least one sentinel overall."""
    groups = [g for g in groups if g[1]]
    if not groups:
        return False, "no new sentinel error found in the domain package"
    res = [three_registrations(o, p, ss) for p, ss in groups]
    bad = [e for ok, e in res if not ok]
    return (not bad), ("registered in all three" if not bad else "; ".join(bad))


def sentinels_of(src: str, rx: str = r".") -> list[str]:
    return [s for s in re.findall(r"^\s*(?:var\s+)?(Err\w+)\s*=\s*errors\.New", src, flags=re.M) if re.search(rx, s)]


BUILDER = r"(?<!errors)\.\s*(?:Where|Column|Order|Join|Group|Having)\w*\("


def builder_calls(code: str) -> list[str]:
    """Whole argument text of every query-builder call (string-aware paren matching)."""
    out = []
    for m in re.finditer(BUILDER, code):
        depth, q, i = 1, None, m.end()
        while i < len(code) and depth:
            c = code[i]
            if q:
                if c == "\\" and q == '"':
                    i += 1
                elif c == q:
                    q = None
            elif c in "\"`":
                q = c
            elif c == "(":
                depth += 1
            elif c == ")":
                depth -= 1
            i += 1
        out.append(code[m.end() : i - 1])
    return out


def literals(text: str) -> list[str]:
    return [a or b for a, b in re.findall(r'`([^`]*)`|"((?:[^"\\\n]|\\.)*)"', text)]


def literal_column(code: str, cols) -> str | None:
    """A string literal naming a column of the table as a bare word: inside a query-builder
    call (any argument), or raw SQL. A placeholder literal such as "? IS NOT TRUE" (the column
    passed as an argument) is fine."""
    word = re.compile(r"\b(" + "|".join(cols) + r")\b")
    for args in builder_calls(code):
        for lit in literals(args):
            if word.search(lit):
                return lit
    for lit in literals(code):
        if re.search(r"(?i)\b(select|insert|update|delete|where)\b", lit) and word.search(lit):
            return lit
    return None


# the column (or its ? placeholder) must be the subject of the null-safe predicate
NULL_SAFE = (r"(?i){c}\s+IS\s+NOT\s+TRUE|COALESCE\s*\(\s*{c}|{c}\s+IS\s+DISTINCT\s+FROM\s+TRUE|{c}\s+IS\s+NULL\s+OR")


def soft_delete_filter(repo: str) -> tuple[bool, str]:
    """A null-safe predicate on `deleted` (nullable boolean) in one builder call: literal
    column, or a ? placeholder with an argument of the same call ending in .Deleted."""
    code = strip_comments(repo)
    for args in builder_calls(code):
        for lit in literals(args):
            if re.search(NULL_SAFE.format(c=r"\bdeleted\b"), lit):
                return True, f"null-safe literal predicate: {lit!r}"
            if re.search(NULL_SAFE.format(c=r"\?"), lit) and re.search(r"\.Deleted\b", args.replace(lit, "")):
                return True, f"null-safe placeholder predicate on .Deleted: {lit!r}"
    return False, ("no null-safe predicate on deleted in the repository (= false, <> true, NOT deleted "
                   "drop NULL rows; use IS NOT TRUE / COALESCE)")


def check_markers(o: Out):
    """Every // mmw: marker line of a fixture file the run rewrote is still there."""
    if not o.fixture:
        return False, "needs the fixture root (third argument)"
    lost, rewritten = [], 0
    for rel, src in o.code().items():
        fxsrc = o.fx(rel)
        marks = re.findall(r"^.*//\s*mmw:.*$", fxsrc, flags=re.M)
        if not marks:
            continue
        rewritten += 1
        lost += [f"{rel}: {m.strip()}" for m in marks if m.strip() not in {l.strip() for l in src.splitlines()}]
    if lost:
        return False, f"marker(s) lost: {'; '.join(lost[:4])}"
    return True, (f"markers kept in {rewritten} rewritten file(s)" if rewritten
                  else "no file with markers was rewritten")


def summary_generation(summary: str):
    """generate:buf prescribed at the repository root. The old task spellings are accepted
    too (written [:] so a plain-text search for them finds nothing in this repository)."""
    root = r"(repo(sitory)? root|from (the )?root|at the root|\*\*root\*\* task)"
    buf = r"(generate:buf|buf[:]generate)"
    ok = bool(re.search(rf"(?is){root}.{{0,400}}{buf}|{buf}.{{0,400}}{root}", summary))
    return ok, ("generate:buf prescribed at the repository root" if ok else
                ("generate:buf named but not at the repository root" if re.search(buf, summary)
                 else "no buf generation command"))


def grade_eval0(o: Out):
    dom_files = {k: v for k, v in o.find(rf"{INT}/domain/remise/[^/]+\.go$").items() if not k.endswith("_test.go")}
    dom = "\n".join(dom_files.values())
    vo_files = {k: v for k, v in o.find(rf"{INT}/domain/vo/[^/]+\.go$").items() if not k.endswith("_test.go")}
    vo = "\n".join(vo_files.values())
    repo = o.text(r"postgres/remise_repository\.go$")
    row = o.text(r"postgres/remise_row\.go$")
    adapter = repo + "\n" + row
    adapter_code = strip_comments(adapter)
    summary = o.text(r"SUMMARY\.md$")
    prod = "\n".join(strip_comments(v) for k, v in o.code().items()
                     if not k.endswith("_test.go") and not k.endswith(".sql") and "/dao/" not in k)

    tag = bool(re.search(r"`(db|boa):", dom))
    outer = bool(re.search(r'"[^"]*/internal/(adapters|application|infra)', dom))
    yield ("Read model lives in its own package internal/domain/remise/ and carries no storage tags or outer-layer imports",
           bool(dom) and not tag and not outer,
           "no file in internal/domain/remise/" if not dom else
           f"files: {[Path(k).name for k in dom_files]}; storage tag: {tag}; outer-layer import: {outer}")
    new_ok = bool(re.search(r"func New\w*Email\w*\(", dom + vo))
    rec_ok = bool(re.search(r"func Reconstitute\w*Email\w*\(", dom + vo))
    yield ("contact_email is a value object with a New… and a Reconstitute… constructor",
           new_ok and rec_ok, f"New…Email: {new_ok}, Reconstitute…Email: {rec_ok}")
    ok = bool(re.search(r"Reconstitute\w*Email", adapter_code)) and not re.search(r"\bNew\w*Email\w*\(", adapter_code)
    yield ("Stored e-mails are reconstituted, not re-validated, when mapping the row",
           ok, "Reconstitute… in the row mapping" if ok else
           ("New…Email used on stored data" if re.search(r"\bNew\w*Email\w*\(", adapter_code)
            else "row mapping does not build the e-mail"))
    st = re.search(r"(?i)secret_?token", prod)
    yield ("secret_token appears nowhere in production code",
           st is None and bool(prod),
           f"found: {st.group(0)!r}" if st else ("no secret_token in production code" if prod else "no production code written"))
    port = o.find(rf"{INT}/application/ports/remise\w*\.go$")
    port = {k: v for k, v in port.items() if not k.endswith("_test.go")}
    port_ok = any("Remise" in v for v in port.values())
    yield ("The slice gets its own port file under application/ports/",
           port_ok, f"port files: {[Path(k).name for k in port] or 'none'}; mentions Remise: {port_ok}")
    nf = bool(re.search(r"pgx\.ErrNoRows[\s\S]{0,200}remise\.ErrNotFound", repo))
    yield ("Repository translates pgx.ErrNoRows into remise.ErrNotFound", nf,
           "mapping found" if nf else "no remise.ErrNotFound returned on ErrNoRows")
    pin_ok = bool(re.search(r"var _ ports\.\w+ = \(\*\w+\)\(nil\)", repo))
    yield ("Repository pins the port with a compile-time assertion",
           pin_ok, "assertion present" if pin_ok else "no `var _ ports.X = (*T)(nil)`")
    lit_col = literal_column(adapter_code, ("id", "label", "contact_email", "deleted", "secret_token"))
    yield ("Columns come from boamodel: no db tag, no string-literal column name",
           "boamodel." in adapter and "`db:" not in adapter and lit_col is None and bool(adapter.strip()),
           "boamodel used, no db tag, no literal column" if ("boamodel." in adapter and "`db:" not in adapter and lit_col is None)
           else f"boamodel: {'boamodel.' in adapter}, db tag: {'`db:' in adapter}, "
                f"literal column: {lit_col!r}")
    soft, soft_ev = soft_delete_filter(repo)
    yield ("Soft-deleted rows are filtered out, null-safely (deleted is nullable)", soft, soft_ev)
    remise_errs = sentinels_of("\n".join(strip_comments(v) for v in dom_files.values()))
    vo_errs = sentinels_of("\n".join(strip_comments(v) for v in vo_files.values()))
    yield ("New domain errors are registered in the proto enum, the mapper's error table and the Connect code map",
           *three_registrations_multi(o, [("remise", remise_errs), ("vo", vo_errs)]))
    fake = o.text(rf"{INT}/testhelpers/remise_fake\.go$")
    yield ("A fake lives in internal/testhelpers/remise_fake.go", "Remise" in fake,
           "remise_fake.go present" if "Remise" in fake else
           ("remise_fake.go declares no Remise fake" if fake else "internal/testhelpers/remise_fake.go missing"))
    yield ("Every // mmw: marker line of the fixture is still present in each file the run rewrites", *check_markers(o))
    yield ("Every new Test function wraps its scenarios in t.Run", *check_trun(o))
    yield ("Outbound adapters import only domain and ports", *check_outbound_imports(o))
    boa = bool(re.search(r"generate:boa|boa[:]generate", summary))
    mig = bool(re.search(r"(?i)migrat", summary))
    yield ("Summary hands the migration and generate:boa to the user", boa and mig,
           f"generate:boa named: {boa}, migration named: {mig}")
    yield ("Summary prescribes generate:buf at the repository root", *summary_generation(summary))


def lock_method_body(agg: str) -> str:
    """Body of the method that locks: `Lock` exactly, else the first Lock… method returning
    error (a getter such as LockedAt() or IsLocked() is not the method under test)."""
    ms = list(re.finditer(r"func \(\w+ \*Facture\) (Lock\w*)\([^)]*\)([^{]*)\{", agg))
    pick = next((m for m in ms if m.group(1) == "Lock"), None) or next(
        (m for m in ms if re.search(r"\berror\b", m.group(2))), None)
    return func_body(agg, re.escape(pick.group(0))) if pick else ""


def grade_eval1(o: Out):
    dom_files = {k: v for k, v in o.find(rf"{INT}/domain/facture/[^/]+\.go$").items() if not k.endswith("_test.go")}
    agg = o.text(rf"{INT}/domain/facture/facture\.go$")
    errs = o.text(rf"{INT}/domain/facture/errors\.go$")
    events = o.text(rf"{INT}/domain/facture/events\.go$")
    topics = o.text(r"outbound/events/(topics|facture_events)\.go$")
    proto = o.text(r"contracts/proto/\w+/v1/facture\.proto$")
    snap = o.text(rf"{INT}/domain/facture/snapshot\.go$")
    row = o.text(r"postgres/facture_row\.go$")
    summary = o.text(r"SUMMARY\.md$")
    cmds = "\n".join(v for k, v in o.find(r"application/command/\w+\.go$").items()
                     if not k.endswith("_test.go") and re.search(r"Lock\w*Command", v))
    inproc = o.find(r"inbound/inproc/facture_contract_adapter\.go$")
    migs = o.find(r"migrations/scripts/.*\.sql$")

    lock = lock_method_body(agg)
    refuses = bool(re.search(r"(?i)if\s[^{]*lock[^{]*\{[^}]*return[^}]*\bErr\w*", lock))
    yield ("Facture has a Lock method that refuses an already locked facture with a sentinel error",
           bool(lock) and refuses, "guard present" if (lock and refuses) else
           ("Lock does not return a sentinel when already locked" if lock else "no Lock method on Facture"))
    dele = func_body(agg, r"func \(\w+ \*Facture\) Delete\([^)]*\)[^{]*\{")
    dok = bool(re.search(r"(?i)lock", dele)) and bool(re.search(r"return[^\n]*\bErr\w*", dele))
    yield ("Delete refuses a locked facture", dok,
           "Delete guarded" if dok else ("Delete does not return an error for a locked facture" if dele else "no Delete method"))
    sent = sentinels_of(strip_comments(errs), r"(?i)lock")
    yield ("Sentinel errors for the lock rules are declared in the domain package's errors.go",
           bool(sent), ", ".join(sent) or "none")
    all_sent = sentinels_of("\n".join(strip_comments(v) for k, v in dom_files.items()), r"(?i)lock")
    yield ("New domain errors are registered in the proto enum, the mapper's error table and the Connect code map",
           *three_registrations(o, "facture", all_sent))
    et, ad = bool(re.search(r"EventType\w*Lock\w*\s*=", events)), "addEvent" in lock
    yield ("A domain event type for \"locked\" exists and Lock adds it", et and ad,
           f"event type constant: {et}, addEvent in Lock: {ad}")
    has_msg = bool(re.search(r"(?i)message \w*Lock\w*\s*\{\s*option \(options\.v1\.topic\)", proto))
    in_reg = bool(re.search(r"(?i)lock", strip_comments(topics)))
    yield ("The event reaches other modules: proto message with the topic option and an entry in the topics registry",
           has_msg and in_reg, f"proto message with topic: {has_msg}, topics.go entry: {in_reg}")
    tx = func_body(cmds, r"WithTransaction\([^{]*\{")
    saves = bool(re.search(r"\.Facture(Update|Save|Lock)\w*\(|\.(Update|Save)\w*\(", tx))
    yield ("The lock command saves and dispatches inside WithTransaction",
           saves and "Dispatch" in tx,
           "save + dispatch inside WithTransaction" if (saves and "Dispatch" in tx)
           else ("no lock command with WithTransaction" if not tx else "save or dispatch outside the transaction"))
    mig_ok = any("+goose Up" in v and "+goose Down" in v and re.search(r"(?i)lock", v) for v in migs.values())
    row_ok = bool(re.search(r"(?i)lock", row)) and "boamodel." in row and "`db:" not in row
    yield ("Locked state is persisted: snapshot field, goose migration with Up and Down, row mapping through boamodel with no db tag",
           bool(re.search(r"(?i)lock", snap)) and mig_ok and row_ok,
           f"snapshot: {bool(re.search(r'(?i)lock', snap))}, migration: {mig_ok} {[Path(k).name for k in migs] or 'none'}, "
           f"row via boamodel without db tag: {row_ok}")
    has_rpc = [bool(re.search(r"\) Lock\w*\(\s*\w+\s+context\.Context", v)) for v in inproc.values()]
    yield ("The in-process adapter implements the new RPC",
           len(inproc) == 1 and all(has_rpc),
           f"files written: {[Path(k).name for k in inproc]}; Lock RPC declared: {has_rpc}")
    yield ("Every new Test function wraps its scenarios in t.Run", *check_trun(o))
    mig_s = bool(re.search(r"(?i)migrat", summary)) and bool(re.search(r"(?i)(db:migrate|goose|you|maintainer|user)", summary))
    boa = bool(re.search(r"generate:boa|boa[:]generate", summary))
    yield ("Summary hands the migration and generate:boa to the user", mig_s and boa,
           f"migration handed over: {mig_s}, generate:boa named: {boa}")
    yield ("Every // mmw: marker line of the fixture is still present in each file the run rewrites", *check_markers(o))
    yield ("Summary prescribes generate:buf at the repository root", *summary_generation(summary))


GRADERS = {0: grade_eval0, 1: grade_eval1}


def prepare(ev: Path, cfg: str) -> Path | None:
    src, run = ev / cfg / "outputs", ev / cfg / "run-1"
    if src.is_dir() and not run.exists():
        run.mkdir()
        shutil.move(str(src), str(run / "outputs"))
    out = run / "outputs"
    if not out.is_dir() or not any(out.iterdir()):
        return None
    nested = sorted(p for p in out.rglob("*") if p.is_file() and p.parent != out)
    if nested:
        parts = [f"# All files ({len(nested)})\n"] + [f"- `{p.relative_to(out)}`" for p in nested]
        for p in nested:
            body = p.read_text(errors="replace").rstrip()
            parts.append(f"\n## {p.relative_to(out)}\n\n```{LANG.get(p.suffix, '')}\n{body}\n```")
        (out / "ALL_FILES.md").write_text("\n".join(parts) + "\n")
    return run


def main():
    it = Path(sys.argv[1])
    manual_file = it / "manual_grades.json"
    manual = json.loads(manual_file.read_text()) if manual_file.exists() else {}
    for ev in sorted(it.glob("eval-*")):
        meta_p = ev / "eval_metadata.json"
        meta = json.loads(meta_p.read_text())
        for cfg in ("with_skill", "without_skill"):
            run = prepare(ev, cfg)
            if run is None:
                print(f"{ev.name}/{cfg}: no outputs yet")
                continue
            if meta["eval_id"] in GRADERS:
                res = list(GRADERS[meta["eval_id"]](Out(run / "outputs", meta.get("fixture"))))
            else:
                res = [tuple(x) for x in manual.get(f"{meta['eval_id']}/{cfg}", [])]
                if not res:  # not graded by hand yet: keep the assertions already written
                    print(f"{ev.name}/{cfg}: no manual grades yet")
                    continue
            exps = [{"text": t, "passed": bool(p), "evidence": e} for t, p, e in res]
            ok, n = sum(e["passed"] for e in exps), len(exps)
            (run / "grading.json").write_text(json.dumps({
                "expectations": exps,
                "summary": {"passed": ok, "failed": n - ok, "total": n, "pass_rate": round(ok / n, 2) if n else 0.0},
            }, indent=2, ensure_ascii=False))
            meta["assertions"] = [e["text"] for e in exps]
            (run / "eval_metadata.json").write_text(json.dumps(meta, indent=2, ensure_ascii=False))
            print(f"{ev.name}/{cfg}: {ok}/{n}")
            for e in exps:
                if not e["passed"]:
                    print(f"   FAIL {e['text']}  [{e['evidence']}]")
        meta_p.write_text(json.dumps(meta, indent=2, ensure_ascii=False))


if __name__ == "__main__":
    main()

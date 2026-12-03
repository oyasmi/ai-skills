"""CLI edges that must fail closed: usage, secrets, and output paths."""

from __future__ import annotations

import io
import json
import sys
from pathlib import Path

import pytest

from akqry.cli import _handle, build_parser, main
from akqry.errors import AkqryError


def _run(argv: list[str]) -> dict:
    return _handle(build_parser().parse_args(argv))


def _fetch(root: str, *extra: str) -> list[str]:
    return ["fetch", "stock_demo", "--akshare-path", root, *extra]


def test_json_usage_error_is_an_envelope(capsys: pytest.CaptureFixture[str]) -> None:
    with pytest.raises(SystemExit) as raised:
        main(["fetch", "--json"])
    assert raised.value.code == 2
    captured = capsys.readouterr()
    payload = json.loads(captured.out)
    assert captured.err == ""
    assert payload["ok"] is False
    assert payload["error"]["code"] == "usage_error"
    assert payload["error"]["retryable"] is False


def test_json_flag_before_the_command_still_emits_an_envelope(
    capsys: pytest.CaptureFixture[str],
) -> None:
    with pytest.raises(SystemExit) as raised:
        main(["--json", "nope"])
    assert raised.value.code == 2
    payload = json.loads(capsys.readouterr().out)
    assert payload["error"]["code"] == "usage_error"


def test_human_usage_error_exits_on_stderr(capsys: pytest.CaptureFixture[str]) -> None:
    with pytest.raises(SystemExit) as raised:
        main(["fetch"])
    assert raised.value.code == 2
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "function" in captured.err


def test_version_human_and_json(capsys: pytest.CaptureFixture[str]) -> None:
    assert main(["version"]) == 0
    human = capsys.readouterr().out
    assert "akqry_version" in human

    assert main(["version", "--json"]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["ok"] is True
    assert payload["command"] == "version"
    assert payload["result"]["akqry_version"]


def test_unknown_function_exits_4(capsys: pytest.CaptureFixture[str], fake_akshare: str) -> None:
    code = main(["fetch", "missing_fn", "--akshare-path", fake_akshare, "--json"])
    assert code == 4
    payload = json.loads(capsys.readouterr().out)
    assert payload["error"]["code"] == "function_not_found"


def test_unexpected_exception_hides_its_message_unless_debug(
    capsys: pytest.CaptureFixture[str], monkeypatch
) -> None:
    def explode(_args):
        raise RuntimeError("secret-boom")

    monkeypatch.setattr("akqry.cli._handle", explode)

    assert main(["doctor", "--json"]) == 1
    hidden = capsys.readouterr().out
    payload = json.loads(hidden)
    assert payload["error"]["code"] == "internal_error"
    assert payload["error"]["message"] == "Unexpected akqry error."
    assert payload["error"]["details"] == {"exception_type": "RuntimeError"}
    assert "secret-boom" not in hidden
    assert "traceback" not in payload["error"]

    assert main(["doctor", "--json", "--debug"]) == 1
    revealed = json.loads(capsys.readouterr().out)
    assert "secret-boom" in revealed["error"]["traceback"]


@pytest.mark.parametrize("explicit_cache", [False, True], ids=["environment", "flag"])
def test_doctor_reports_the_runtime_without_calling_interfaces(
    fake_akshare: str, tmp_path: Path, isolated_akqry_env, explicit_cache: bool
) -> None:
    cache = tmp_path / "doctor-cache" if explicit_cache else isolated_akqry_env.cache
    argv = ["doctor", "--akshare-path", fake_akshare]
    if explicit_cache:
        argv.extend(["--cache-dir", str(cache)])
    payload = _run(argv)

    assert payload["ok"] is True
    assert payload["result"]["akshare_version"] == "test"
    assert Path(payload["result"]["akshare_module_path"]) == (
        Path(fake_akshare) / "akshare" / "__init__.py"
    ).resolve()
    assert payload["result"]["output_formats_available"]["jsonl"] is True
    assert payload["result"]["output_formats_available"]["csv"] is True
    reported = Path(payload["result"]["cache_dir"])
    assert reported == cache.resolve()
    assert reported.is_relative_to(tmp_path.resolve())
    assert cache.is_dir()
    assert not list(cache.iterdir())
    if explicit_cache:
        assert not isolated_akqry_env.cache.exists()
    assert not isolated_akqry_env.call_log.exists()


@pytest.mark.parametrize(
    "extra",
    [
        ["--limit", "0"],
        ["--limit", "-3"],
        ["--min-coverage", "1.1"],
        ["--min-coverage", "nan"],
        ["--min-coverage", "inf"],
    ],
)
def test_search_rejects_bounds_outside_zero_to_one(fake_akshare: str, extra: list[str]) -> None:
    with pytest.raises(AkqryError) as raised:
        _run(["search", "demo", "--akshare-path", fake_akshare, *extra])
    assert raised.value.code == "usage_error"


@pytest.mark.parametrize(
    "extra",
    [
        ["--timeout", "0"],
        ["--timeout", "-1"],
        ["--timeout", "inf"],
        ["--retries", "-1"],
        ["--delay", "-0.1"],
        ["--preview-rows", "-1"],
    ],
)
def test_fetch_rejects_bad_budgets_before_calling(
    fake_akshare: str, tmp_path: Path, monkeypatch, extra: list[str]
) -> None:
    log = tmp_path / "calls.log"
    monkeypatch.setenv("AKQRY_TEST_CALL_LOG", str(log))
    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, *extra))
    assert raised.value.code == "usage_error"
    assert not log.exists()


@pytest.mark.parametrize(
    "payload",
    ["[]", "null", "1", '{"n": NaN}', '{"n": Infinity}', '{"n": -Infinity}'],
)
def test_params_json_rejects_non_objects_and_nonfinite_numbers(
    fake_akshare: str, payload: str
) -> None:
    with pytest.raises(AkqryError) as raised:
        _run(["fetch", "typed_demo", "--akshare-path", fake_akshare, "--params-json", payload])
    assert raised.value.code == "invalid_parameter"


def test_params_file_rejects_missing_directory_and_duplicate_keys(
    fake_akshare: str, tmp_path: Path
) -> None:
    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, "--params-file", str(tmp_path / "missing.json")))
    assert raised.value.code == "invalid_parameter"
    assert not (tmp_path / "missing.json").exists()

    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, "--params-file", str(tmp_path)))
    assert raised.value.code == "invalid_parameter"

    bad = tmp_path / "bad.json"
    bad.write_text("[]", encoding="utf-8")
    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, "--params-file", str(bad)))
    assert raised.value.code == "invalid_parameter"

    duplicate = tmp_path / "duplicate.json"
    duplicate.write_text('{"symbol": "000001"}', encoding="utf-8")
    with pytest.raises(AkqryError) as raised:
        _run(
            _fetch(
                fake_akshare,
                "--params-json",
                '{"symbol": "999999"}',
                "--params-file",
                str(duplicate),
            )
        )
    assert raised.value.code == "invalid_parameter"
    assert "duplicate" in raised.value.message


def test_params_file_reads_stdin_without_consuming_a_path(fake_akshare: str, monkeypatch) -> None:
    monkeypatch.setattr(sys, "stdin", io.StringIO('{"symbol": "000001", "n": 2}'))
    payload = _run(_fetch(fake_akshare, "--params-file", "-"))
    assert payload["ok"] is True
    assert payload["result"]["rows"] == 2


@pytest.mark.parametrize("spec", ["symbol=a,,b", "symbol=a,a", "symbol=only", "not-a-pair"])
def test_for_each_rejects_empty_duplicate_and_single_values(
    fake_akshare: str, tmp_path: Path, monkeypatch, spec: str
) -> None:
    log = tmp_path / "calls.log"
    monkeypatch.setenv("AKQRY_TEST_CALL_LOG", str(log))
    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, "--for-each", spec, "--output", str(tmp_path / "{}.jsonl")))
    assert raised.value.code == "usage_error"
    assert not log.exists()
    assert list(tmp_path.glob("*.jsonl")) == []


def test_sanitized_batch_labels_that_collide_do_not_call_upstream(
    fake_akshare: str, tmp_path: Path, monkeypatch
) -> None:
    log = tmp_path / "calls.log"
    monkeypatch.setenv("AKQRY_TEST_CALL_LOG", str(log))
    with pytest.raises(AkqryError) as raised:
        _run(
            _fetch(
                fake_akshare,
                "--for-each",
                "symbol=a/b,a_b",
                "--output",
                str(tmp_path / "{}.jsonl"),
            )
        )
    assert raised.value.code == "usage_error"
    assert "same output path" in raised.value.message
    assert not log.exists()
    assert list(tmp_path.glob("*.jsonl")) == []
    assert list(tmp_path.glob(".*akqry.tmp")) == []


def test_batch_labels_cannot_escape_the_output_directory(fake_akshare: str, tmp_path: Path) -> None:
    out_dir = tmp_path / "batch"
    out_dir.mkdir()
    outside = tmp_path / "escape.jsonl"
    payload = _run(
        _fetch(
            fake_akshare,
            "--for-each",
            "symbol=../escape,ok",
            "--output",
            str(out_dir / "{}.jsonl"),
        )
    )

    assert payload["ok"] is True
    escaped = out_dir / ".._escape.jsonl"
    assert escaped.is_file()
    assert (out_dir / "ok.jsonl").is_file()
    assert escaped.resolve().is_relative_to(out_dir.resolve())
    assert not outside.exists()
    # The filename is sanitized; the parameter value itself is left intact.
    assert "../escape" in escaped.read_text(encoding="utf-8").replace("\\/", "/")


def test_missing_output_parent_is_not_created(
    fake_akshare: str, tmp_path: Path, monkeypatch
) -> None:
    log = tmp_path / "calls.log"
    monkeypatch.setenv("AKQRY_TEST_CALL_LOG", str(log))
    destination = tmp_path / "missing" / "out.jsonl"
    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, "--output", str(destination)))
    assert raised.value.code == "write_failed"
    assert not destination.parent.exists()
    assert not log.exists()


def test_output_symlink_is_resolved_before_the_write(fake_akshare: str, tmp_path: Path) -> None:
    """--output is canonicalized, so a symlink is the target file, not a container."""
    outside = tmp_path / "outside.jsonl"
    outside.write_text("keep-me", encoding="utf-8")
    link = tmp_path / "out.jsonl"
    try:
        link.symlink_to(outside)
    except NotImplementedError:
        pytest.skip("symbolic links are unavailable on this platform")
    except OSError as exc:
        if getattr(exc, "winerror", None) != 1314:
            raise
        pytest.skip("creating symbolic links requires Windows Developer Mode or the symlink privilege")

    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, "--output", str(link)))
    assert raised.value.code == "output_exists"
    assert link.is_symlink()
    assert outside.read_text(encoding="utf-8") == "keep-me"

    payload = _run(_fetch(fake_akshare, "--output", str(link), "--overwrite"))
    assert payload["ok"] is True
    assert link.is_symlink()
    assert "000001" in outside.read_text(encoding="utf-8")
    assert list(tmp_path.glob(".*akqry.tmp")) == []

    dangling = tmp_path / "dangling.jsonl"
    missing = tmp_path / "missing" / "real.jsonl"
    dangling.symlink_to(missing)
    with pytest.raises(AkqryError) as raised:
        _run(_fetch(fake_akshare, "--output", str(dangling)))
    assert raised.value.code == "write_failed"
    assert dangling.is_symlink()
    assert not missing.exists()


def test_secret_parameters_are_redacted_in_stdout_and_the_sidecar(
    fake_akshare: str, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    output = tmp_path / "out.jsonl"
    secret = "super-secret-value"
    token = "token-value-should-not-leak"
    code = main(
        [
            "fetch",
            "secret_demo",
            "--akshare-path",
            fake_akshare,
            "--json",
            "--output",
            str(output),
            "--params-json",
            json.dumps({"symbol": "000001", "api_key": secret, "access_token": token}),
        ]
    )
    captured = capsys.readouterr()
    sidecar_path = tmp_path / "out.jsonl.meta.json"
    blob = "\n".join(
        (
            captured.out,
            captured.err,
            output.read_text(encoding="utf-8"),
            sidecar_path.read_text(encoding="utf-8"),
        )
    )

    assert code == 0
    assert secret not in blob
    assert token not in blob
    sidecar = json.loads(sidecar_path.read_text(encoding="utf-8"))
    assert sidecar["provenance"]["parameters"] == {
        "symbol": "000001",
        "api_key": "<redacted>",
        "access_token": "<redacted>",
    }
    assert "<redacted>" in captured.out

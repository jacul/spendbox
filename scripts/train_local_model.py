#!/usr/bin/env python3
"""SpendBox Local Model Training & Folder Benchmark Pipeline (Apple Silicon / MLX -> GGUF -> Ollama).

Runs 100% locally on your trusted workstation (zero cloud LLM exposure):
  1. Exports penny-verified ($0.00) statement + category examples via `spendbox export-training-data`
  2. Fine-tunes a unified LoRA adapter via `mlx_lm` (auto-sizing iterations from epochs x dataset size)
  3. Fuses LoRA weights into de-quantized safetensors (`mlx_lm fuse --de-quantize`)
  4. Converts & quantizes to GGUF (default Q4_K_M) via llama.cpp and imports into Ollama
  5. Benchmarks a trained or base model against held-out PDFs or any folder of PDFs (`--eval-dir`)
     and writes a single consolidated report file (`--report-file`, Markdown or JSON).

SECURITY: Never commit --work-dir outputs (JSONL datasets, fine-tuned weights, or statement reports) to Git.
"""

from __future__ import annotations

import argparse
import datetime as dt
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(
        description="Train and/or benchmark a local SpendBox model on Apple Silicon (MLX -> GGUF -> Ollama)."
    )
    p.add_argument("--data", type=Path, help="SpendBox data directory (parsed/, raw/, config/, state/)")
    p.add_argument(
        "--base-model",
        default=os.environ.get("SPENDBOX_BASE_MODEL", "mlx-community/Qwen3-4B-Instruct-2507-4bit"),
        help="HuggingFace / MLX base model for training (default: %(default)s)",
    )
    p.add_argument(
        "--work-dir",
        type=Path,
        default=Path(os.environ.get("SPENDBOX_TRAIN_DIR", str(Path.home() / ".cache" / "spendbox-train"))),
        help="Working directory outside Git repo (default: %(default)s)",
    )
    p.add_argument(
        "--out-name",
        default=os.environ.get("SPENDBOX_MODEL_NAME", "spendbox-local"),
        help="Output model / Ollama tag name to train or evaluate (default: %(default)s)",
    )
    p.add_argument(
        "--models",
        default="",
        help="Optional comma-separated Ollama model tags for --eval-only comparison (overrides --out-name for eval)",
    )
    p.add_argument(
        "--eval-dir",
        type=Path,
        help="Folder of PDF statements to evaluate recursively (instead of dataset/holdout-pdfs.txt)",
    )
    p.add_argument(
        "--report-file",
        type=Path,
        help="Output path for consolidated report (.md or .json; default: <work-dir>/eval-report.md)",
    )
    p.add_argument("--think", action="store_true", help="Pass -think to spendbox dry-run during evaluation")
    p.add_argument("--holdout-months", type=int, default=2, help="Newest N months reserved for validation/eval (default: 2)")
    p.add_argument("--epochs", type=float, default=1.0, help="Target training epochs when --iters is omitted (default: 1.0)")
    p.add_argument("--iters", type=int, default=0, help="Explicit LoRA iterations (0 = auto from epochs x train examples)")
    p.add_argument("--batch-size", type=int, default=1, help="LoRA micro-batch size (default: 1)")
    p.add_argument("--grad-accum", type=int, default=4, help="Gradient accumulation steps for stability (default: 4)")
    p.add_argument("--lora-rank", type=int, default=8, help="LoRA rank (default: 8)")
    p.add_argument("--lora-scale", type=float, default=16.0, help="MLX LoRA scale (default: 16.0)")
    p.add_argument("--lr", type=float, default=1e-5, help="Learning rate (default: 1e-5, standard for MLX LoRA)")
    p.add_argument("--max-seq-length", type=int, default=4096, help="Max token sequence length (default: 4096)")
    p.add_argument("--quant", default="q8_0", help="GGUF quantization type (default: q8_0; avoids double 4-bit quant loss from 4-bit MLX bases)")
    p.add_argument(
        "--llama-cpp-dir",
        type=Path,
        default=Path(os.environ["LLAMA_CPP_DIR"]) if os.environ.get("LLAMA_CPP_DIR") else None,
        help="Path to local llama.cpp checkout containing convert_hf_to_gguf.py",
    )
    p.add_argument(
        "--ollama-url",
        default=os.environ.get("SPENDBOX_LLM_URL", "http://127.0.0.1:11434/v1"),
        help="OpenAI-compatible LLM URL for evaluation (default: %(default)s)",
    )
    p.add_argument(
        "--gguf",
        type=Path,
        help="Serve this GGUF directly via `llama-server --reasoning-budget 0` during evaluation (avoids Ollama Qwen3 reasoning-parser issues)",
    )
    p.add_argument("--eval-only", action="store_true", help="Shortcut for --skip-export --skip-train --skip-fuse --skip-gguf")
    p.add_argument("--skip-export", action="store_true", help="Reuse existing dataset in <work-dir>/dataset")
    p.add_argument("--skip-train", action="store_true", help="Skip LoRA training and reuse existing adapters in <work-dir>/adapters")
    p.add_argument("--skip-fuse", action="store_true", help="Skip MLX fuse and reuse existing fused weights in <work-dir>/fused")
    p.add_argument("--skip-gguf", action="store_true", help="Stop after MLX fuse (skip GGUF + Ollama import)")
    p.add_argument("--skip-eval", action="store_true", help="Skip final benchmark")
    return p.parse_args()


def require_cmd(name: str) -> str:
    path = shutil.which(name)
    if not path:
        sys.exit(f"ERROR: required command '{name}' not found in PATH.")
    return path


def run(cmd: list[str], *, capture: bool = False) -> subprocess.CompletedProcess[str]:
    print(f"    $ {' '.join(cmd)}", flush=True)
    return subprocess.run(
        cmd,
        check=True,
        text=True,
        stdout=subprocess.PIPE if capture else None,
        stderr=subprocess.PIPE if capture else None,
    )


def count_lines(path: Path) -> int:
    if not path.is_file():
        return 0
    with path.open("r", encoding="utf-8") as f:
        return sum(1 for line in f if line.strip())


def export_dataset(args: argparse.Namespace, dataset_dir: Path) -> dict:
    if not args.data:
        sys.exit("ERROR: --data <spendbox-data-dir> is required (unless --skip-export / --eval-only is set).")
    require_cmd("spendbox")
    require_cmd("pdftotext")
    print(f"\n==> [1/5] Exporting verified ($0.00) dataset from {args.data}...")
    res = run(
        [
            "spendbox",
            "export-training-data",
            "-data",
            str(args.data),
            "-out",
            str(dataset_dir),
            "-holdout-months",
            str(args.holdout_months),
        ],
        capture=True,
    )
    summary = json.loads(res.stdout)
    print(
        f"    Statements used={summary.get('statements_used', 0)} "
        f"(skipped={summary.get('statements_skipped', 0)}), "
        f"train={summary.get('train_examples', 0)}, "
        f"valid={summary.get('valid_examples', 0)}, "
        f"holdout_pdfs={len(summary.get('holdout_pdfs') or [])}"
    )
    return summary


def train_lora(args: argparse.Namespace, dataset_dir: Path, adapter_dir: Path) -> None:
    if importlib.util.find_spec("mlx_lm") is None:
        sys.exit(
            "ERROR: Python package 'mlx-lm' is not installed in this interpreter.\n"
            "Install it in a venv:\n"
            "  python3 -m venv ~/.venvs/mlx && source ~/.venvs/mlx/bin/activate && pip install mlx-lm"
        )

    n_train = count_lines(dataset_dir / "train.jsonl")
    if n_train == 0:
        sys.exit(f"ERROR: {dataset_dir / 'train.jsonl'} is empty. Ingest verified statements first.")

    if args.iters > 0:
        iters = args.iters
    else:
        raw_iters = int(round((n_train / max(args.batch_size, 1)) * args.epochs))
        iters = max(40, min(600, raw_iters))

    eval_every = max(10, min(50, iters // 4))
    save_every = max(25, min(100, iters // 2))

    lora_cfg = {
        "model": args.base_model,
        "train": True,
        "fine_tune_type": "lora",
        "optimizer": "adamw",
        "data": str(dataset_dir),
        "adapter_path": str(adapter_dir),
        "batch_size": args.batch_size,
        "grad_accumulation_steps": args.grad_accum,
        "iters": iters,
        "learning_rate": args.lr,
        "lr_schedule": {
            "name": "cosine_decay",
            "warmup": min(20, max(5, iters // 10)),
            "warmup_init": args.lr * 0.05,
            "arguments": [args.lr, iters, args.lr * 0.1],
        },
        "steps_per_report": 10,
        "steps_per_eval": eval_every,
        "val_batches": 10,
        "save_every": save_every,
        "max_seq_length": args.max_seq_length,
        "grad_checkpoint": True,
        "mask_prompt": True,
        "num_layers": 16,
        "clear_cache_threshold": 2048,
        "lora_parameters": {
            "rank": args.lora_rank,
            "scale": args.lora_scale,
            "dropout": 0.05,
        },
    }
    cfg_path = args.work_dir / "lora_config.yaml"
    cfg_path.write_text(json.dumps(lora_cfg, indent=2) + "\n", encoding="utf-8")

    if adapter_dir.exists():
        shutil.rmtree(adapter_dir)
    adapter_dir.mkdir(parents=True, exist_ok=True)
    print(
        f"\n==> [2/5] Running MLX LoRA fine-tune ({iters} iters for {n_train} train examples, "
        f"lr={args.lr}, rank={args.lora_rank}, scale={args.lora_scale}, grad_accum={args.grad_accum})..."
    )
    run([sys.executable, "-m", "mlx_lm", "lora", "--config", str(cfg_path)])
    verify_adapter_sanity(args.base_model, adapter_dir)


def verify_adapter_sanity(base_model: str, adapter_dir: Path) -> None:
    """Verify the trained adapter emits valid JSON and stops cleanly before spending time fusing/GGUF."""
    print("    Verifying trained adapter emits valid JSON on synthetic sanity check...", flush=True)
    probe = (
        "import json, re, sys\n"
        "from mlx_lm import load, generate\n"
        "m, tok = load(sys.argv[1], adapter_path=sys.argv[2])\n"
        "prompt = '<|im_start|>system\\nYou are a precision bank statement transaction extractor. Return ONLY valid JSON.\\n<|im_end|>\\n"
        "<|im_start|>user\\nTarget account: Sample Checking (type: checking, last4: 1234)\\nStatement closing date: 2026-03-11\\nPage 1 of 1:\\n\\n02/15 COFFEE SHOP $12.50<|im_end|>\\n<|im_start|>assistant\\n'\n"
        "out = generate(m, tok, prompt=prompt, max_tokens=160, verbose=False).strip()\n"
        "print('SANITY_OUT:', repr(out[:200]))\n"
        "cleaned = re.sub(r'(?is)<think>.*?</think>', '', out).strip()\n"
        "s, e = cleaned.find('{'), cleaned.rfind('}')\n"
        "assert s != -1 and e > s, f'no JSON object in output: {cleaned!r}'\n"
        "obj = json.loads(cleaned[s:e+1])\n"
        "assert isinstance(obj, dict) and 'transactions' in obj, f'unexpected JSON keys: {obj}'\n"
    )
    res = subprocess.run([sys.executable, "-c", probe, base_model, str(adapter_dir)], text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    print("   ", res.stdout.strip().splitlines()[-1] if res.stdout.strip() else "")
    if res.returncode != 0:
        sys.exit(f"ERROR: Trained adapter failed JSON sanity check (possible lr/scale collapse):\n{res.stdout}")


def fuse_adapters(args: argparse.Namespace, adapter_dir: Path, fused_dir: Path) -> None:
    if importlib.util.find_spec("mlx_lm") is None:
        sys.exit("ERROR: Python package 'mlx-lm' is not installed in this interpreter.")
    print(f"\n==> [3/5] Fusing LoRA weights into de-quantized safetensors at {fused_dir}...")
    if fused_dir.exists():
        shutil.rmtree(fused_dir)
    run(
        [
            sys.executable,
            "-m",
            "mlx_lm",
            "fuse",
            "--model",
            args.base_model,
            "--adapter-path",
            str(adapter_dir),
            "--save-path",
            str(fused_dir),
            "--dequantize",
        ]
    )


def convert_to_gguf_and_import(args: argparse.Namespace, fused_dir: Path, gguf_dir: Path) -> Path | None:
    print(f"\n==> [4/5] Converting fused model to GGUF ({args.quant})...")
    convert_script: Path | None = None
    if args.llama_cpp_dir and (args.llama_cpp_dir / "convert_hf_to_gguf.py").is_file():
        convert_script = args.llama_cpp_dir / "convert_hf_to_gguf.py"
    elif found := shutil.which("convert_hf_to_gguf.py"):
        convert_script = Path(found)

    quantize_bin = shutil.which("llama-quantize")
    if not convert_script or not quantize_bin:
        print(
            "WARNING: llama.cpp GGUF tools not found (need convert_hf_to_gguf.py and llama-quantize).\n"
            "Install and resume without re-training:\n"
            "  brew install llama.cpp\n"
            "  git clone --depth 1 https://github.com/ggml-org/llama.cpp /tmp/llama.cpp\n"
            f"  {Path(__file__).name} --skip-export --skip-train --work-dir {args.work_dir} --llama-cpp-dir /tmp/llama.cpp\n"
            f"Fused safetensors are saved at: {fused_dir}",
            file=sys.stderr,
        )
        return None

    quant_lower = args.quant.lower()
    final_gguf = gguf_dir / f"{args.out_name}-{args.quant}.gguf"
    if quant_lower in ("q8_0", "bf16", "f16"):
        run([sys.executable, str(convert_script), str(fused_dir), "--outtype", quant_lower, "--outfile", str(final_gguf)])
    else:
        bf16_gguf = gguf_dir / f"{args.out_name}-bf16.gguf"
        run([sys.executable, str(convert_script), str(fused_dir), "--outtype", "bf16", "--outfile", str(bf16_gguf)])
        run([quantize_bin, str(bf16_gguf), str(final_gguf), args.quant])
        bf16_gguf.unlink(missing_ok=True)
    print(f"    Built quantized GGUF: {final_gguf}")

    if shutil.which("ollama"):
        modelfile = args.work_dir / "Modelfile"
        modelfile.write_text(
            f'FROM {final_gguf}\n'
            'TEMPLATE """{{- range .Messages }}<|im_start|>{{ .Role }}\n'
            '{{ .Content }}<|im_end|>\n'
            '{{ end }}<|im_start|>assistant\n'
            '"""\n'
            'PARAMETER stop "<|im_start|>"\n'
            'PARAMETER stop "<|im_end|>"\n'
            'PARAMETER stop "<|endoftext|>"\n'
            'PARAMETER temperature 0\n'
            'PARAMETER repeat_penalty 1.05\n'
            'PARAMETER num_ctx 16384\n',
            encoding="utf-8",
        )
        print(f"    Registering Ollama model '{args.out_name}'...")
        run(["ollama", "create", args.out_name, "-f", str(modelfile)])
    else:
        print(f"    Ollama not in PATH; copy {final_gguf} directly to your server for llama-server or Ollama.")
    return final_gguf


def discover_eval_pdfs(args: argparse.Namespace, dataset_dir: Path) -> list[Path]:
    if args.eval_dir:
        if not args.eval_dir.is_dir():
            sys.exit(f"ERROR: --eval-dir '{args.eval_dir}' is not an existing directory.")
        pdfs = sorted(
            p for p in args.eval_dir.rglob("*")
            if p.is_file() and p.suffix.lower() == ".pdf" and not p.name.startswith(".")
        )
        if not pdfs:
            sys.exit(f"ERROR: no .pdf files found under '{args.eval_dir}'.")
        return pdfs

    holdout_file = dataset_dir / "holdout-pdfs.txt"
    if not holdout_file.is_file():
        return []
    return [Path(line.strip()) for line in holdout_file.read_text(encoding="utf-8").splitlines() if line.strip()]


def parse_dry_run_stdout(stdout: str) -> dict[str, str]:
    parsed: dict[str, str] = {}
    for line in stdout.splitlines():
        if ":" in line:
            k, v = line.split(":", 1)
            parsed[k.strip().lower()] = v.strip()
    return parsed


def run_dry_run_streaming(cmd: list[str]) -> tuple[int, str, str]:
    """Run spendbox dry-run while streaming stderr ([llm] progress) live and capturing stdout + stderr."""
    proc = subprocess.Popen(
        cmd,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    stderr_lines: list[str] = []
    assert proc.stderr is not None and proc.stdout is not None
    for line in proc.stderr:
        sys.stderr.write(line)
        sys.stderr.flush()
        stderr_lines.append(line)
    stdout_text = proc.stdout.read()
    rc = proc.wait()
    return rc, stdout_text, "".join(stderr_lines)


def render_markdown_report(report: dict) -> str:
    lines = [
        "# SpendBox Local LLM Evaluation Report",
        "",
        f"- **Generated:** {report['generated_at']}",
        f"- **Source:** `{report['source']}` ({report['pdf_count']} PDF(s))",
        f"- **Endpoint:** `{report['ollama_url']}`",
        "",
        "## Model Summary",
        "",
        "| Model | Pass-1 ($0.00) | Final ($0.00) | Pass Rate | Retries | Total Time | Avg Time / PDF |",
        "| :--- | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]
    for m in report["models"]:
        pct = f"{m['pass_rate'] * 100:.1f}%"
        lines.append(
            f"| `{m['model']}` | {m['pass1']}/{m['total']} | {m['passed']}/{m['total']} | {pct} | {m['retries']} | {m['total_elapsed_sec']:.1f}s | {m['avg_elapsed_sec']:.1f}s |"
        )

    for m in report["models"]:
        lines.extend([
            "",
            f"## Results: `{m['model']}` ({m['passed']}/{m['total']} passed, {m['pass1']}/{m['total']} on pass 1)",
            "",
            "| PDF | Account | Statement | Txs | Time | Retries | Status | Reconciliation / Error |",
            "| :--- | :--- | :--- | ---: | ---: | ---: | :---: | :--- |",
        ])
        failures = []
        for r in m["results"]:
            status = "PASS" if r["passed"] else "FAIL"
            msg = (r.get("reconciliation") or r.get("error") or "").replace("|", "\\|")
            acct = (r.get("account") or "-").replace("|", "\\|")
            stmt = (r.get("statement") or "-").replace("|", "\\|")
            txs = r.get("transactions") or "-"
            retries = r.get("retries", 0)
            lines.append(
                f"| `{r['pdf']}` | {acct} | {stmt} | {txs} | {r['elapsed_sec']:.1f}s | {retries} | **{status}** | {msg} |"
            )
            if not r["passed"]:
                failures.append(r)

        if failures:
            lines.extend(["", f"### Failure Details (`{m['model']}`)", ""])
            for r in failures:
                lines.append(f"- **`{r['pdf']}`** ({r['elapsed_sec']:.1f}s):")
                detail = r.get("stdout") or r.get("error") or "unknown error"
                lines.append("  ```text")
                for dl in detail.splitlines():
                    lines.append(f"  {dl}")
                lines.append("  ```")
    lines.append("")
    return "\n".join(lines)


def start_llama_server(gguf_path: Path, port: int = 11435) -> tuple[subprocess.Popen, str]:
    require_cmd("llama-server")
    cmd = [
        "llama-server",
        "-m", str(gguf_path),
        "--host", "127.0.0.1",
        "--port", str(port),
        "-c", "16384",
        "-ngl", "99",
        "--reasoning-budget", "0",
        "--repeat-penalty", "1.05",
        "--no-webui",
    ]
    print(f"    Starting temporary llama-server on 127.0.0.1:{port} ({gguf_path.name}, --reasoning-budget 0)...", flush=True)
    log_path = gguf_path.parent / "llama-server-eval.log"
    log_f = log_path.open("w", encoding="utf-8")
    proc = subprocess.Popen(cmd, stdout=log_f, stderr=subprocess.STDOUT)
    import urllib.request
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            log_f.close()
            sys.exit(f"ERROR: llama-server exited early (see {log_path}).")
        try:
            with urllib.request.urlopen(f"http://127.0.0.1:{port}/health", timeout=1) as r:
                if r.status == 200:
                    return proc, f"http://127.0.0.1:{port}/v1"
        except Exception:
            time.sleep(0.5)
    proc.terminate()
    log_f.close()
    sys.exit(f"ERROR: llama-server did not become healthy within 45s (see {log_path}).")


def evaluate_statements(args: argparse.Namespace, dataset_dir: Path, built_gguf: Path | None = None) -> None:
    pdfs = discover_eval_pdfs(args, dataset_dir)
    if not pdfs:
        return
    require_cmd("spendbox")

    gguf_to_serve = args.gguf or (built_gguf if (built_gguf and not args.models) else None)
    srv_proc: subprocess.Popen | None = None
    eval_url = args.ollama_url
    if gguf_to_serve:
        if not gguf_to_serve.is_file():
            sys.exit(f"ERROR: --gguf file not found: {gguf_to_serve}")
        srv_proc, eval_url = start_llama_server(gguf_to_serve)

    try:
        _run_evaluation(args, dataset_dir, pdfs, eval_url)
    finally:
        if srv_proc is not None:
            srv_proc.terminate()
            try:
                srv_proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                srv_proc.kill()


def _run_evaluation(args: argparse.Namespace, dataset_dir: Path, pdfs: list[Path], eval_url: str) -> None:
    models = [m.strip() for m in args.models.split(",") if m.strip()] if args.models else [args.out_name]
    report_path = args.report_file or (args.work_dir / "eval-report.md")
    report_path.parent.mkdir(parents=True, exist_ok=True)

    model_reports = []
    for model_name in models:
        print(f"\n==> Evaluating '{model_name}' on {len(pdfs)} PDF(s) via {eval_url} (strict $0.00 gate)...", flush=True)
        results = []
        passed = 0
        pass1 = 0
        total_retries = 0
        total_elapsed = 0.0

        for idx, pdf_path in enumerate(pdfs, 1):
            rel_name = str(pdf_path.relative_to(args.eval_dir)) if args.eval_dir else pdf_path.name
            print(f"\n--- [{model_name}] ({idx}/{len(pdfs)}) {rel_name} ---", flush=True)
            cmd = [
                "spendbox",
                "dry-run",
                "-llm-url",
                eval_url,
                "-llm-model",
                model_name,
                "-profile",
                "llm",
            ]
            if args.think:
                cmd.append("-think")
            cmd.append(str(pdf_path))

            t0 = time.monotonic()
            rc, stdout_text, stderr_text = run_dry_run_streaming(cmd)
            elapsed = round(time.monotonic() - t0, 2)
            total_elapsed += elapsed
            ok = rc == 0
            retries = stderr_text.count("running repair retry")
            total_retries += retries
            if ok:
                passed += 1
                if retries == 0:
                    pass1 += 1

            fields = parse_dry_run_stdout(stdout_text)
            tx_count = ""
            if raw_tx := fields.get("transactions", ""):
                m_tx = re.match(r"(\d+)", raw_tx)
                tx_count = m_tx.group(1) if m_tx else raw_tx

            err_line = ""
            if not ok and not fields.get("reconciliation"):
                non_empty = [ln.strip() for ln in stderr_text.splitlines() if ln.strip()]
                err_line = non_empty[-1] if non_empty else f"exit code {rc}"

            print(f"    => {'PASS' if ok else 'FAIL'} ({elapsed:.1f}s, retries={retries}) {fields.get('reconciliation') or err_line}", flush=True)
            results.append(
                {
                    "pdf": rel_name,
                    "passed": ok,
                    "retries": retries,
                    "elapsed_sec": elapsed,
                    "account": fields.get("account", ""),
                    "statement": fields.get("statement", ""),
                    "transactions": tx_count,
                    "parsed_debits": fields.get("parsed debits", ""),
                    "parsed_credits": fields.get("parsed credits", ""),
                    "control_totals": fields.get("control totals", ""),
                    "reconciliation": fields.get("reconciliation", ""),
                    "error": err_line,
                    "stdout": stdout_text.strip(),
                }
            )

        model_reports.append(
            {
                "model": model_name,
                "passed": passed,
                "pass1": pass1,
                "retries": total_retries,
                "total": len(pdfs),
                "pass_rate": round(passed / len(pdfs), 4),
                "total_elapsed_sec": round(total_elapsed, 2),
                "avg_elapsed_sec": round(total_elapsed / len(pdfs), 2),
                "results": results,
            }
        )

    report = {
        "generated_at": dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "source": str(args.eval_dir) if args.eval_dir else str(dataset_dir / "holdout-pdfs.txt"),
        "pdf_count": len(pdfs),
        "ollama_url": eval_url,
        "models": model_reports,
    }

    if report_path.suffix.lower() == ".json":
        report_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    else:
        report_path.write_text(render_markdown_report(report), encoding="utf-8")

    print(f"\n==> Consolidated report written to: {report_path}")
    for m in model_reports:
        print(f"    {m['model']}: {m['passed']}/{m['total']} passed ({m['pass_rate'] * 100:.1f}%, pass-1: {m['pass1']}/{m['total']}, retries: {m['retries']}), avg {m['avg_elapsed_sec']:.1f}s/PDF")


def main() -> None:
    args = parse_args()
    if args.eval_only:
        args.skip_export = True
        args.skip_train = True
        args.skip_fuse = True
        args.skip_gguf = True

    dataset_dir = args.work_dir / "dataset"
    adapter_dir = args.work_dir / "adapters"
    fused_dir = args.work_dir / "fused"
    gguf_dir = args.work_dir / "gguf"
    if not args.eval_only:
        for d in (dataset_dir, adapter_dir, gguf_dir):
            d.mkdir(parents=True, exist_ok=True)
    else:
        args.work_dir.mkdir(parents=True, exist_ok=True)

    if not args.eval_only:
        print("==> SpendBox Local Training Pipeline")
        print(f"    Base model: {args.base_model}")
        print(f"    Work dir:   {args.work_dir}")
        print(f"    Out name:   {args.out_name} ({args.quant})")

    if not args.skip_export:
        export_dataset(args, dataset_dir)
    if not args.skip_train:
        train_lora(args, dataset_dir, adapter_dir)
    if not args.skip_fuse:
        fuse_adapters(args, adapter_dir, fused_dir)

    final_gguf = None
    if not args.skip_gguf:
        final_gguf = convert_to_gguf_and_import(args, fused_dir, gguf_dir)
    if not args.skip_eval and (args.eval_only or args.skip_gguf or final_gguf is not None):
        evaluate_statements(args, dataset_dir, built_gguf=final_gguf)

    if not args.eval_only:
        print(f"\nDone! Private artifacts are strictly in: {args.work_dir}")
        print("Reminder: Never commit training JSONL datasets or fine-tuned GGUF weights to Git.")


if __name__ == "__main__":
    main()

---
name: tma1-lock
description: Coordinate local commands across agent sessions and worktrees with TMA1 named locks. Use when running benchmarks, performance comparisons, load tests, heavy builds or test suites, or reserving a shared GPU or test cluster from this machine.
---

# Coordinate local commands

Use the agreed lock name across sessions. Default to `benchmark` for
machine-wide measurements. Only commands using the same name and
`TMA1_DATA_DIR` on the same machine coordinate.

```bash
tma1 lock benchmark --shared -- cargo build --release
tma1 lock benchmark --shared -- cargo test
tma1 lock benchmark -- cargo bench
```

Use a shared lock for work that can overlap other builds or tests but
would skew measurements. Run the measurement under the exclusive lock
(the default). Keep preparation and analysis outside the exclusive window.
For a separate resource, use its own name, such as `gpu-0` or `cluster-dev`.

Wait by default. If independent work is available, try
`tma1 lock benchmark --try -- cargo bench`. Exit 75 with `lock busy` means
the command did not start. Do other work and retry with the same name.
The child can also exit 75, so check stderr before retrying.

Keep the protected command in the foreground. Descendants that inherit
the lock can keep it held. Lock files remain after release. Never delete
one to bypass contention.

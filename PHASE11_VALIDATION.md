# Phase 11: rootless Podman tmpfs ownership and guarded execution

## Decision

**Go for the Podman sandbox mount fix; no-go for ChatGPT Plan task-selector exposure.** The worker now starts under rootless Podman 5.4.2 with the same private scratch ownership and isolation settings. The complete model-to-recorded-evidence chain remains unproven in one task. The ChatGPT Plan provider remains test-only and absent from the general selector. No production target or live OpenAI endpoint was contacted.

## Failure mechanism

`sandbox/docker.go` constructs the worker `HostConfig.Tmpfs` map in `DockerBackend.ensureTask`. Before this change the create request sent:

```json
{
  "Image": "artex-worker:local",
  "User": "10001:10001",
  "WorkingDir": "/workspace",
  "HostConfig": {
    "ReadonlyRootfs": true,
    "CapDrop": ["ALL"],
    "SecurityOpt": ["no-new-privileges:true"],
    "PidsLimit": 512,
    "Memory": 2147483648,
    "NanoCpus": 2000000000,
    "NetworkMode": "artex-task-<id>",
    "Binds": ["<task-workspace>:/workspace:rw"],
    "Tmpfs": {
      "/tmp": "rw,noexec,nosuid,size=512m",
      "/home/exec": "rw,nosuid,size=128m,uid=10001,gid=10001,mode=0700",
      "/usr/local/lib/artex-pycache/workspace": "rw,noexec,nosuid,size=64m,uid=10001,gid=10001,mode=0700",
      "/usr/local/lib/artex-pycache/tmp": "rw,noexec,nosuid,size=64m,uid=10001,gid=10001,mode=0700",
      "/usr/local/lib/artex-pycache/home/exec": "rw,noexec,nosuid,size=64m,uid=10001,gid=10001,mode=0700"
    }
  }
}
```

The Docker-compatible Podman create endpoint returned **HTTP 500**, `unknown mount option "uid=10001"` before the worker started. A disposable direct CLI run with `--network none --read-only --user 10001:10001 --tmpfs /home/exec:rw,nosuid,size=128m,uid=10001,gid=10001,mode=0700` returned `Error: unknown mount option "uid=10001": invalid mount option`. Thus the failure is in Podman's tmpfs option parser, not ARTEX's request serialization or a Docker-compatible API translation. Omitting ownership made the mount `0:0 700`, unwritable by the worker.

The host runs rootless Podman **5.4.2**. Its UID map is container `0` → host `1000` (one ID), then container `1..65536` → host `100000..165535`; its GID map is container `0` → host `1002`, then container `1..65536` → host `100000..165535`. `/etc/subuid` and `/etc/subgid` both allocate `100000:65536` to the invoking user. Container ID `10001` maps to host ID `110000`. The host process's own `/proc/self/{uid,gid}_map` is identity mapped; the nested container has the rootless map above.

The [Podman 5.4.2 run manual](https://docs.podman.io/en/v5.4.2/markdown/podman-run.1.html) lists `U`/`chown` for tmpfs ownership and `tmpfs-mode`/`tmpfs-size` for typed tmpfs mounts. Its `--tmpfs` section shows mode and Linux mount flags, but does not document numeric `uid=` and `gid=` as accepted by this Podman parser. A disposable CLI container with `--tmpfs /home/exec:rw,nosuid,size=128m,mode=0700,U` started as `10001:10001`; `stat` returned `10001:10001 700` and an unprivileged write succeeded. The same option string was accepted by the Docker-compatible `POST /containers/create` endpoint and the container started with that ownership. `chown=true` in the `--tmpfs` string was rejected, so the supported spelling here is `U`.

## Fix and effective isolation

The runner reads the engine `/version` component name before creating a worker. For `Podman Engine`, it sends `rw,nosuid,size=128m,mode=0700,U` for `/home/exec` and `rw,noexec,nosuid,size=64m,mode=0700,U` for each of the three writable pycache subtrees. For Docker Engine it retains the existing numeric `uid=10001,gid=10001` forms. An unreadable or malformed version response prevents worker creation. No fallback removes the ownership requirement. `/tmp` remains `rw,noexec,nosuid,size=512m`.

The real runner/client/container test verified, inside the rootless Podman worker: UID and GID `10001`, effective and bounding capabilities zero, `NoNewPrivs=1`, each private scratch root `10001:10001 0700` and writable, `noexec` on `/tmp` and all pycache tmpfs mounts, `nosuid` on all five scratch mounts, read-only `/etc`, no JWT/secret/config mounts, no credential variables, and no access to another task's workspace or the proxy-only audit log. The generated worker spec still pins `CapDrop=[ALL]`, `no-new-privileges:true`, PID limit `512`, memory `2 GiB`, CPU quota `2`, one task workspace bind, and the per-task internal network. The test also read cgroup-v2 `memory.max=2147483648`, `pids.max=512`, and `cpu.max=200000 100000` from inside the Podman worker. Python cache protection, cancellation/kill cleanup, and post-kill egress quiescence passed. A live Docker Engine was not available on this host; its unchanged numeric tmpfs spec is covered by the unit test.

## Real execution, egress, and recovery evidence

The opt-in `TestDockerSandboxE2EContainment` now uses ARTEX's authenticated `RunnerServer` and `Client` around the real `DockerBackend`, worker image, and egress proxy. On the rootless socket it passed worker creation, harmless command execution, proxy denials for metadata and an arbitrary out-of-scope IP, SOCKS denial, direct-socket bypass prevention, separate audit-log ownership, cross-task workspace isolation, and kill-switch termination. With `ARTEX_SANDBOX_TEST_TARGET_IP=192.168.122.1`, a listener bound only to that local synthetic address received exactly one approved HTTP request and the proxy wrote an `allow` audit entry. The first Wi-Fi-address probe was refused by host networking and was not treated as an egress-policy result. No production address was used.

The PostgreSQL-backed mock Responses engine fixture passed its separate real `Engine.Run` → planner → worker path. It held a synthetic graph write pending, executed it once after approval, blocked a denied call, cancelled another pending call, rejected late approval, rejected a different task's consent, and prevented further mock model requests after revocation. A fresh database handle also re-resolved the bound authorization while rejecting a different principal and task; a fresh SQL connection observed the live approval as `pending` before decision. The mock Responses compatibility test passed its provider-error/no-fallback case. Existing component tests exercise the HTTP recorder, finding traffic export, and restart/recovery behavior separately. These checks do **not** show a single model-requested action using the real container and then producing an ARTEX traffic exchange linked to a finding.

## Regression results

The all-package Go run used explicit package paths because this checkout has a protected `data/exec-home` directory. Frontend tests ran in the cached Node 22 image. PostgreSQL tests used disposable databases on the local Podman `artex_default` network and a mock Responses service.

| Check | Result |
| --- | --- |
| All Go source packages | Passed, `go test <all source package paths> -count=1`. |
| Go race suite | Passed, `go test -race -p 2 <all source package paths> -count=1` (35 packages; `traffic` took 574 seconds). |
| PostgreSQL guarded ChatGPT Plan / real engine fixture | Passed for `db`, `server`, `agent`, and `chatgptplan`. |
| Full PostgreSQL `db`, `server`, `agent`, `chatgptplan` suites | Passed. `db`, `agent`, and `chatgptplan` passed in the full package run; `server` passed when its compiled test binary ran from `/src/server` with an accessible executable path. |
| PostgreSQL focused race and traffic/recovery component tests | Passed for the guarded `db`, `server`, `agent`, and `chatgptplan` fixture patterns and the separate server traffic/recovery patterns. |
| Podman sandbox real-container test | Passed with local synthetic HTTP target, authenticated runner path, and ownership checks. |
| Frontend auth, OpenAI-compatible, scope approval, task egress, traffic stream, reducers | Passed, 156 tests in the final reducer suite. |

The change does not modify API-key provider routing. The broad Go and frontend regressions retain that compatibility coverage.

The first full PostgreSQL `server` attempt failed only in `TestIsolationSelfTestPassesAsRoot`: the Go command placed its test binary under a `0700` build directory, and the test's UID-10001 self-exec could not traverse it. An intermediate direct-binary attempt ran from `/src` and failed tests that resolve `../scripts` and `../Dockerfile` relative to the package directory. The final rerun compiled the test binary to an executable `/tmp/phase11-server.test`, ran it from `/src/server`, and exited successfully. These were test-harness path/permission errors, not changed sandbox settings.

## Remaining limitations and gate

The real engine fixture still uses synthetic graph tools and a stub sandbox executor for model-driven work. The separate real-container fixture does not use `record_fact`/`prove_goal`, the ARTEX traffic recorder, or a task-and-finding-linked exchange. Approval replay across a full process restart, terminal provider error handling inside a resumed engine task, and cumulative task budget settlement are also not established in one end-to-end fixture. Existing focused tests cover parts of those contracts, but they are not a substitute for the combined task path. Therefore **do not enable ChatGPT Plan in the general task selector or run it against production targets**. Keep the provider test-only until one isolated mock-model task exercises approved target HTTP through the recorder, evidence linkage, recovery, cancellation, and terminal no-fallback behavior together.

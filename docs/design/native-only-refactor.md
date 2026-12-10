# gh-sr 优化设计：Native-Only 单宿主机多项目 CI 架构

- 状态：已实施（native-only 一步到位，含 §2.4 运行时优化与 §2.5 容量模型；JIT 池化列为后续演进）
- 日期：2026-12-10
- 范围：完全放弃 GitHub Agentic Workflows（gh-aw）支持与 DinD（Docker-in-Docker）容器模式；
  gh-sr 只保留 **native runner** 一种执行模型，同一宿主机上以多 pool / 多 slot
  承接多个项目的常规 CI。

## 0. 非目标与前提

成立条件（不满足时应停留在现有 container 模式，而不是做本次重构）：

- 宿主机数量以单机为主（远程多机 fleet 不是本次优化对象，但重构不应破坏现有的
  SSH 远程 host 能力）；
- 运行的都是**可信的内部项目** CI（私有仓库、团队自有代码）。native runner 以宿主
  用户身份直接执行 job 代码，与 fork PR / 不可信代码同机运行不兼容；
- 没有 job 需要 DinD 本身：job 内部的 `container:` 与 `services:` 由宿主机 Docker
  daemon 直接承担（native 原生支持）；只有「job 里再起特权 dockerd / buildkit
  privileged 构建」这类用例需要 DinD，迁移前必须盘点（见 §7）。

非目标：JIT ephemeral 池管理器、常驻 agent 守护进程——列为后续演进（§5 Phase C），
不进本次重构。

## 1. 背景：现状的成本结构

当前系统有两条执行路径（native / container），且 container 路径中混入了大量
为 gh-aw 设计的机制。单宿主机多项目常规 CI 场景下，主要浪费如下：

| # | 问题 | 证据 |
|---|---|---|
| 1 | container 每 slot 一套 inner dockerd + 独立 image store，镜像跨 slot 重复拉取/存储；为此衍生 registry mirror + prefetch 两套常驻服务与同步逻辑 | `internal/registry`（2494 行含测试）、`internal/runner/container.go` |
| 2 | 镜像指纹把 gh-sr CLI 版本也 hash 进去，每次 gh-sr 发版都触发全部 container 池 rebuild | `containerImageLayoutRevision`，`internal/runner/container.go:45-68` |
| 3 | 启动 stagger 是平方级等待：循环内 `Sleep(i*stagger)` 累加，12 slot × 3s 默认 = 198s 纯等待 | `internal/runner/runner.go:193-197` |
| 4 | native setup 每实例重复下载 runner tarball、重复跑 `installdependencies.sh`，且实例间串行 | `setupNative`，`internal/runner/native.go:280-391` |
| 5 | 没有 host 级容量约束：各池 `count` 自由累加，超配只能靠事后 load 发现；`cpus`/`memory` 上限只在 container 模式有效，native 被校验拒绝 | `internal/config/config.go` 校验；issue #640 |
| 6 | 分池拓扑下空闲容量不可复用：repo-scoped 池的 idle slot 不能承接其他项目 job | 配置模型 `RunnerConfig.Scope` |
| 7 | job hooks（`_work` 属主修复、残留 `.git` 修复、孤儿进程清扫）只在 container 镜像内，native 用户在各仓库 workflow 里手写 workaround（如本仓库 `ci.yml` 的 Repair stale workspace 步骤） | `internal/runner/agentic-runner-image/hooks/` |
| 8 | 本地 Actions cache server、registry mirror、shared volume、toolcache bake 等子系统默认开启，却只对 container 池有效；native 池完全绕过 | `ensureContainerServices` 守卫，`internal/ops/service_hosts.go:81-89` |

代码规模（2026-12-10 实测，含测试）：`internal/agentic` 1290 行、
`internal/cache` 1659 行、`internal/registry` 2494 行、`internal/sharedcache` 404 行、
`internal/dockerutil` 855 行、`internal/hostsvc` 478 行、`internal/runner/container.go`
1406 行 + `container_test.go` 3325 行、镜像资产（Dockerfile/entrypoint/hooks/apt 清单）
1224 行、lockfiles 检查三件套 564 行，ops 侧 cache/registry/service/images/rebuild
文件簇约 4100 行——合计完整删除约 1.6 万行，另有分散在 config/doctor/disk/github/cmd/tui
中的容器章节约 3~5k 行。

## 2. 目标架构

### 2.1 原则

1. **一种执行模型**：只支持 native。删除「模式」概念后，`RunnerConfig` 不再有
   `runner_mode`/`profile` 分支，Manager、ops、doctor、TUI 的分发逻辑全部塌缩为单路径。
2. **host 是容量单位，pool 是路由单位，slot 是隔离单位**：
   - 容量（CPU/内存预算）在 host 级声明与校验；
   - pool（原 RunnerConfig）只负责注册范围（repo/org）、label 与配额份额；
   - slot（实例）是进程实体，独立目录/凭据/`_work`。
3. **信任边界显式化**：native = 跑可信代码。文档与 doctor 明确提示 fork 公开仓库
   不应使用本模式。
4. **失败要响亮**：删除的配置字段保留一个大版本的 tombstone 解析，给出可操作的
   迁移错误信息（沿用 `agentic_mcp_ports` 已有先例），而不是静默忽略。
5. **管理面不动摇**：保留 `host.Executor`（SSH/本地双通道）抽象。单机场景的性能
   大头在 job 执行与容量，不在管理命令的进程 spawn；typed 本地直通列为后续项。

### 2.2 组件总览

```
runners.yml
  hosts.<h>.capacity ──► config 容量校验 / doctor 容量报告
                              │
  runners[]（pool）──► ops（并行编排）──► Manager（仅 native）
        │                                     │
        │   ┌─────────────────────────────────┘
        │   ├── runner tarball 缓存 (~/.gh-sr/runner-cache/)
        │   ├── systemd 模板单元 + slice 配额 (Linux)
        │   ├── job hooks + slot 缓存 env (.env 注入)
        │   └── _work/_temp 磁盘预算 (disk prune)
        ▼
  每 slot: 1 个 listener 进程（systemd/launchd/任务计划托管）
```

### 2.3 配置模型

目标形态示例（多项目同机，推荐 org 共享池 + 按项目 label 路由）：

```yaml
hosts:
  main:
    addr: local            # 或 user@host
    capacity:              # 新增，host 级容量预算
      cpu_budget_percent: 80   # 留 20% 给宿主机系统/桌面/突发管理操作
      memory_reserve: "8GiB"   # 预留内存下限（同 memory 语法校验）
      max_slots: 12            # 可选硬顶；缺省由预算推导（见 §2.5）

runners:
  # 推荐拓扑：一个 org 级共享池对所有仓库开放，label 分流
  - name: shared-linux
    org: my-org
    host: main
    count: 8
    labels: [self-hosted, Linux, X64, shared]

  # 重型项目独占池（独立配额与 label）
  - name: flutter-heavy
    repo: owner/flutter-app
    host: main
    count: 2
    labels: [self-hosted, Linux, X64, flutter]
    cpus: "6"          # ← 语义重解释：native 下映射 systemd CPUQuota
    memory: "12g"      # ← 语义重解释：映射 systemd MemoryMax
```

字段处置表：

| 字段 | 处置 |
|---|---|
| `runners[].runner_mode` | 删除；大版本过渡期 tombstone（`container` → 迁移报错，`native` → 提示删除该行） |
| `runners[].profile` / `awf_service_bridge` / `agentic_mcp_ports*` | 删除（前两者已无意义；后者 tombstone 到期一并清除） |
| `container_runner_image.*` | 整段删除，过渡期 tombstone 报错 |
| `cache.*`、`registry_mirror.*`、`shared_caches.*` | 整段删除，过渡期 tombstone 报错（本地 cache 服务的原理性限制见 §4） |
| `npm_registry` | 保留但改为 host 级处理：setup 时写入 runner 用户的 `~/.npmrc`（native 下所有 slot 共享同一用户 HOME，一次写入即可） |
| `runners[].cpus` / `memory` | **保留并重解释**：从「container-only、native 拒绝」改为 native 配额来源（§2.4.2） |
| `hosts[].capacity`（新） | 见上示例；全部可选，缺省行为由 §2.5 推导 |
| `labels` / `count` / `ephemeral` / `group` | 语义不变；per-instance label 别名（`count>1` 时 `<label>-N`）保留 |

### 2.4 运行时设计

#### 2.4.1 slot 生命周期（setup 去重 + 并行）

- **tarball 缓存**：`~/.gh-sr/runner-cache/actions-runner-<os>-<arch>-<version>.tar.gz`
  按版本内容寻址，host 上只从 GitHub 下载一次；各实例从本地缓存解压
  （复用 `toolcachesrc` 已验证的「原子 `.tmp`+`mv`、内容寻址」模式）。
- **依赖只装一次**：`installdependencies.sh` 的执行结果以 host 级 stamp
  （`~/.gh-sr/runner-cache/.deps-<version>`）标记，同版本只跑一次。
- **并行 setup**：实例安装改为 bounded 并行（operator 可调，上限建议 4），
  受同一 host 连接约束：SSH host 仍单连接复用（现有 `hostGroup` 模型），
  并行度体现在命令流水而非连接数。
- Registry token 仍按实例逐个申请（GitHub 语义要求），不做合并。

#### 2.4.2 systemd 拓扑（Linux；其他 OS 保持现有 autostart 机制）

- 每实例 unit 改用**模板单元** `ghsr-runner@.service`（`Instance=%i`），
  unit 文件只生成一份存放在 `~/.config/systemd/user/`（或系统级目录），
  实例增减不再每台生成 unit 文件；现有 `systemdUserUnit`/`systemdSystemUnit`
  生成器改为模板渲染。
- 层级：实例 unit → pool slice（`ghsr-<pool>.slice`）→ host slice（`ghsr.slice`）。
  pool slice 的 `CPUQuota` = 池内总份额；实例的 `CPUQuota`/`MemoryMax`
  由 `cpus`/`memory` 字段或 §2.5 推导默认值填充（unit 生成期注入）。
- macOS（launchd）与 Windows（任务计划）保持现有 per-instance 机制，
  无配额语义（文档注明）。

#### 2.4.3 job hooks 与 slot 环境（从 container 镜像下沉为 native 资产）

hooks 脚本从镜像资产转为 `internal/runner/hooks/*.sh` 以 `go:embed` 随二进制分发，
setup 时写进每个实例目录并在实例 `.env` 中注册
`ACTIONS_RUNNER_HOOK_JOB_STARTED/COMPLETED`（runner 本身会读取目录下 `.env`）：

- **job-started**：修复 `_work` 属主/残留 `.git`（迁移现 container hook 的
  foreign-owned sweep 逻辑，删除仓库 workflow 里逐个手写的 workaround）、
  清理上一 job 残留进程的守卫检查。
- **job-completed**：按现有 allow-list 清扫孤儿进程（chrome/chromedriver/
  ruby 工具链/dart 家族），逻辑从 container hook §4 原样迁移（已实测有效）。
- **删减项**：`/tmp/gh-aw` 清理、gh-aw/AWF 容器过滤、awf-service-bridge 全部删除。
- hooks 以 runner 用户运行；属主修复的提权分支沿用「无 passwordless sudo 则
  best-effort + WARN」的现有策略。

#### 2.4.4 缓存分治

| 类别 | 策略 | 依据 |
|---|---|---|
| npm cacache、pub | 全主机共享（同 `$HOME` 天然共享，无需任何组件） | 内容寻址/原子写，并发安全 |
| gradle | 全主机共享 `~/.gradle` | 自带跨进程文件锁 |
| go-build、pip、cargo 等 | **per-slot 持久目录** `~/.gh-sr/slots/<inst>/cache/<cache>`，setup 时通过实例 `.env` 注入 `GOCACHE`/`PIP_CACHE_DIR` 等 | 并发 trim/替换不安全（现状 `ci.yml` 的 GOCACHE 冲突即此类）；slot 内跨 job 保温，slot 间隔离 |

workflow 内显式设置的 env 优先级高于 `.env`（runner 语义），不覆盖用户意图。
`actions/cache` 照常使用，回流 GitHub 自家缓存服务（取舍见 §4）。

#### 2.4.5 磁盘

- 度量对象从 container 的 `docker-data` 收缩为 native 的 `_work`/`_temp`，
  `MeasureDiskUsage` 删除容器内测块与 `DANGLING-VOLS` 列。
- `disk prune` 增加 per-pool 的 `_work` 容量 LRU：实例 `_work` 超阈值且
  对应 runner idle 时优先清理最久未用的工作区。
- host docker 维护并入 prune 的可选动作：`--prune-docker` 做宿主机
  `image prune -f`/`builder prune`（daemon 全局一份、无内层概念）；
  每日 timer 继续管 `_work`，docker 清理建议低频手动或周度。

### 2.5 容量模型

- **预算推导**（host 探测 cores 与内存，local 读 `/proc`，remote 一次探针）：
  - CPU 预算 = cores × `cpu_budget_percent`（默认 80%）；
  - 内存预算 = 总内存 − `memory_reserve`（默认取总内存 25%）；
  - 建议 slot 数 = min(CPU 预算 / 每 slot 默认核心份额, 内存预算 / 每 slot 默认内存份额)，
    默认份额取 `cpus=2, memory=4g` 的历史经验值并允许 pool 级覆盖。
- **校验落点**：`config.Validate` 只做文件内可判定项（Σcount vs `max_slots`、
  `cpus`/`memory` 语法复用现有 `validateRunnerResourceLimits`）；
  需要 host 信息的推导校验放 doctor（`--capacity` 报告：总 slot、预算、
  每 slot 配额、当前 load 与内存压力、超配结论）与 `up`/`setup` 前置 WARN。

## 3. 删除清单（实施时的逐项边界）

整包删除：

- `internal/agentic/`、`internal/cache/`、`internal/registry/`、
  `internal/sharedcache/`、`internal/dockerutil/`（仅被 cache/registry/doctor
  容器段使用）、`internal/hostsvc/`（仅为上述服务存在）
- `internal/runner/agentic-runner-image/`（Dockerfile/entrypoint/hooks/apt 清单，
  1224 行；其中 hooks 的通用段按 §2.4.3 迁出后删除镜像形态）
- `internal/doctor/lockfiles.go` 及测试、`internal/runner/github.go` 中
  `ListLockWorkflows` 段（唯一消费者即 lockfiles 检查）

文件级删除/塌缩：

- `internal/runner/container.go`、`container_test.go`、`toolcachesrc.go`、
  `environment.go`（containerEnvironment 抽象随唯一后端消失，Manager 单路径化）
- `internal/ops/` 的 `cache.go`、`registry.go`、`images.go`、`service*.go`、
  `rebuild_test.go` 及对应测试簇；`ensureContainerServices`、
  `syncPrefetchAfterStart`、`partitionRebuildTargets` 及 `RebuildImage` 编排删除
- `internal/runner/runner.go`/`native.go`/`disk.go`/`status_batch.go`/`orphans.go`
  中的 container 分支与内层 Docker 测量/清理段
- `internal/config/config.go` 中 `ContainerRunnerImageConfig`、
  `CacheConfig`、`RegistryMirrorConfig`、`SharedCachesConfig`、容器校验与 getter；
  `EffectiveRunnerMode`/`IsContainerMode` 删除，`IsAgentic` 删除
- `cmd/gh-sr/main.go` 的 `rebuild`、`cache`（deploy/status/prune/remove）、
  `images sync` 命令与 `--check-lockfiles`、`--profile` flag
- `internal/session` 的 `DoctorInput.CheckLockfiles` 字段与 lockfiles 接线
- TUI/CLI 状态表的 IMAGE/BUILD 列与 image revision 展示（native 无此概念）
- `internal/probe` 若无其他消费者则一并评估删除（其 tagged-stream 协议主要
  服务于已删探针；disk/status 的 native 探针需先确认归属）

保留并改造：`internal/config`（容量与 tombstone）、`internal/autostart`
（模板单元）、`internal/runner/native.go`（tarball 缓存、hooks 部署）、
`internal/runner/disk.go`（native 度量与 LRU）、`internal/doctor`
（native 检查 + 容量报告）、`internal/diskschedule`（prune timer 不变，范围调整）。

文档删除/重写：删除 `docs/content/guides/agentic-workflows.md`（289 行）、
`local-cache.md`、`registry-mirror.md`；重写 `host-setup.md`、
`configuration.md`、`commands.md`、`architecture.md`、`guides/workflows.md`
（默认拓扑改为 org 共享池）和 `config/runners.yml` 及模板。

CLI 面变化汇总：去掉 `gh sr rebuild`、`gh sr cache *`、`gh sr images sync`、
`doctor --check-lockfiles`、`add --profile`；`gh sr disk` 增加 `--prune-docker`。

## 4. 本地 Actions cache 的取舍（对应删除 cache 服务的决策）

本地 cache server 依赖 fork runner 的 `CUSTOM_ACTIONS_RESULTS_URL` 支持，
stock runner 不认该变量——这是原理性限制，不是配置开关。因此 native-only
必然放弃本地 cache：

- 得：fork runner 镜像与 fork cache server 镜像两条供应链退出（版本追踪、digest
  钉扎、上游同步成本归零）；常驻 `gh-sr-cache` 容器消失。
- 失：`actions/cache` restore 回到 GitHub，慢速链路下每 job 多一段 WAN 时间，
  且受 GitHub 每 repo 缓存配额约束。
- 缓解：§2.4.4 的宿主机持久缓存（slot 级）覆盖大部分「同一台机器反复构建」
  的真实需求，那正是本地 cache 的主要价值来源。

已部署的 `gh-sr-cache`/`gh-sr-registry*` 容器在迁移后成为孤儿：
迁移指引中要求用保留到过渡期的 `gh sr cache remove`（及 registry 对应命令）
卸载，之后才删除命令；在代码删除阶段同步清理 doctor 的 orphan mirror 检查。

## 5. 迁移计划

- **Phase A（当前大版本内，deprecate）**：doctor 对 container/agentic/
  cache/registry/shared_caches 的使用输出 WARN 并指明替代路径；quickinit 与
  文档默认切换为 native 拓扑；§2.4.1/§2.4.3（tarball 缓存、hooks 下沉）等与删除
  正交的优化先行落地并实测基线。
- **Phase B（下一个大版本，breaking）**：执行 §3 全部删除；配置 tombstone
  字段在 `config` 中仅保留解析与报错（`runner_mode: container`、整段
  `container_runner_image:`/`cache:` 等均给出「已移除，请改用 native…」
  的可操作信息），再下一个大版本移除 tombstone。
- **Phase C（可选，后续演进）**：JIT ephemeral 池（准入控制 + scale-to-zero）、
  per-pool Linux 用户（systemd system unit + 独立 HOME，获得廉价的跨项目隔离）、
  本地 typed executor 快路径。这些都建立在本设计单路径模型之上，不回头。

## 6. 测试计划

- 删除随服务消失的测试簇（container/agentic/cache/registry/sharedcache/
  lockfiles/ops service 编排），同步更新 `testutil.MockExecutor` 的期望脚本匹配。
- 新增/改写：
  - 配置：容量校验表驱动测试、`cpus`/`memory` native 合法性、tombstone 报错文案。
  - autostart：模板单元与 slice 生成的 golden 测试（含配额注入）。
  - setup：tarball 缓存命中/未命中（MockExecutor 断言只下载一次）、
    依赖 stamp 只跑一次、并行安装的错误聚合。
  - hooks：从「字符串包含」升级为在 tempdir 夹具中实际执行脚本的行为测试
    （残留 `.git` 修复、属主 sweep 的降级路径、孤儿清扫名单）。
  - doctor：容量报告推导（给定 cores/内存/池配置断言建议 slot 数与结论）、
    native 检查回归。
  - disk：LRU 清理选择、`--prune-docker` 的命令构造。
- CI 门禁不变：`go build ./...`、`go vet ./...`、`go test -race ./...`；
  被删除的 roundtrip bench 随探针一并移除，剩余 bench 不受影响。

## 7. 风险与回滚

- **DinD 用例盘点**：迁移前对所有承接仓库 grep `privileged`、buildkit/dind、
  `--userns` 及 workflow `container.options` 中的特权要求；有此类用例的池
  排除在迁移外（或先改写 workflow 为宿主 docker 原生形态）。
- **安全边界变化**：native 下 job 代码直接以宿主用户运行且共享 docker socket；
  公开仓库/fork 触发的池禁止迁移，文档与 doctor 须明确（对应 §0 前提）。
- **跨平台parity**：配额仅 Linux/systemd 可用；macOS/Windows 维持现有
  autostart，配置字段在这些平台上成为「记录但不强制」——须在文档明说，避免误解。
- **runner 自更新**：native 用 stock runner，默认自更新行为与 container fork
  （`--disableupdate`）不同；升级窗口期可能出现版本混排，属预期行为，文档注明。
- **回滚**：Phase B 的删除合并前打 tag 保留 container 二进制；tombstone 期内
  用户可退回旧版 gh-sr 继续使用 container 池（配置未被改写）。

## 8. 成功指标与验收标准

迁移前后同机测量（基线在 Phase A 采集）：

| 指标 | 目标 |
|---|---|
| 每 slot idle 内存 | 从「listener + inner dockerd + containerd」降为仅 listener（量级下降，实测为准） |
| `gh sr up` 全舰队耗时（12 slot） | ≤ 30s（消除平方 stagger 与串行启动） |
| 首次 setup 总下载量 | 与 slot 数解耦（tarball 只下一次） |
| gh-sr 发版后的强制动作 | 0（无 rebuild 概念） |
| 宿主机上常驻的 gh-sr 托管容器 | 0 |
| 高峰期（全 slot 满载）长尾 job 时延 | 不劣于迁移前，且有容量报告可解释超配 |
| 磁盘占用 | 删除 docker-data 重复层与 cache/registry 存储后显著下降 |
| 维护面 | `go build` 不再 embed 镜像资产；被删测试簇的 CI 时间同步下降 |

## 9. 开放问题

1. `probe` 包在删除容器探针后还有哪些 native 消费者（disk/status 批处理在用），
   保留还是内联——实施时以引用图为准。
2. pool slice 配额在「org 共享池」下是池级一个 slice 即可，per-project 公平
   需要应用层信号（job 来源）——systemd 层做不到，是否接受仅池级配额？
3. per-pool Linux 用户（Phase C）与现有 `$HOME/.gh-sr` 目录所有权模型冲突面，
   需要单独设计，本次仅预留 `systemdSystemUnit` 的 User 维度。
4. `npm_registry` 保留 host 级写入 `~/.npmrc` 是否会与用户手工配置冲突，
   写入应做「托管块」标记以便识别覆盖范围。

---

**预期收益汇总：** 删除约 1.6 万行代码（含测试）与 1224 行镜像资产，消除
fork 双镜像供应链、每 slot 一套 dockerd 的存储/内存税、发版强制 rebuild、
平方级启动等待与每实例重复下载；代价是一次配置 breaking change（有 tombstone
过渡）与放弃本地 cache/registry 公共服务（native 下本就不适用）。单机多项目
场景得到：host 级容量可计算可配额、org 共享池复用空闲容量、缓存按工具安全模型
分治、磁盘与宿主机 docker 一次性管理。

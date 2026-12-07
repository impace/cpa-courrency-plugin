# Release process

Releases are built from public, tagged source by GitHub Actions. The module
dependency on CLIProxyAPI is pinned in `go.mod`, and `go.sum` records its
published checksums; no local SDK checkout or module replacement is used.

## 当前开发状态

2026-12-07 后续容量优化（当前交付）：新增 `scheduler_across_priorities` 能力声明，
跨层级容量降级及有界等待；策略标记 `priority_failover_round_robin_v3`。
复核用户提供的 CPA v8.1.17 源码确认宿主已经支持该声明，未修改宿主源码。
宿主 `sdk/cliproxy/auth`、`internal/pluginhost` 的 `AcrossPriorities` 回归均通过。
插件通过全量 Go 测试、竞态检测、vet、52 项 Node 测试和九组 Linux 原生 ABI 验证，
包括三个优先级 9 满额后使用两个 7、释放后回到 9、等待超时和声明序列化。
另验证释放后等待成功、严格绑定不切换、96 请求竞争一个名额、64 等待者限制、
大等待配置封顶及计数服务异常不降级。当前 Linux amd64 产物位于 `dist/priority-failover-v3/`。
宿主能力测试与真实插件 ABI 测试分别执行；尚未运行真实 CPA/供应商端到端流量，
未部署、未发布、未重建 Windows DLL。此前 v2 产物不包含本段优化。

2026-12-07 全部已限流池轮询修复：当前源码通过 Go 全量测试、竞态检测、vet、
52 项 Node 页面测试和八组 Linux 原生 ABI 检查；已构建 Linux amd64 动态库。
新增回归验证五账号快速完成后持续轮询、候选重排、不同未满占用公平性、满额跳过及释放恢复。
修复前，不同占用回归出现 100 次全部选择首个空闲账号；修复后五账号各 20 次。
诊断策略标记为 `priority_aware_round_robin_v2`，全部已限流池原因是 `limited_round_robin`。
产物位于 `dist/round-robin-v2/linux-amd64/`；本轮未部署真实 CPA、未重建 Windows DLL，
也未验证真实供应商流量。以下旧版本记录不替代本轮验证范围。

目标版本为 `v0.1.10`，尚未发布。改动范围、相对原有实现的调整及原因见
[中文变更记录](CHANGELOG.md)。目前已完成单元测试、竞态检测、静态检查、
Linux amd64 动态库和 Windows amd64 DLL 构建及两平台原生 ABI 加载验证；
这些结果不代表真实 CPA 链路已验证。完整五平台发布打包和其余平台仍待补齐。

2026-12-05 CPAMP 独立端口修复为管理页面增加可保存的 CPA 服务地址，
覆盖账号配置、用量、提供商和诊断请求。本轮通过 52 项 Node 页面逻辑测试、
Go 全量测试、竞态检测、vet，并构建 Linux amd64 插件、执行八组原生 ABI 检查。
Chrome 使用本地双端口替身验证连接、配置保存回读、用量、诊断及刷新恢复，
未修改或部署真实 CPA / CPAMP 服务，也未重建其他平台。

2026-12-05 第二轮复核后的最终检查：补齐用量索引、保留 Unix 特殊权限位，
并修正配置页历史恢复时的认证副本。当前源码重新通过 Go 全量测试、竞态检测、vet、
模块校验、46 项 Node 页面逻辑测试、Linux amd64 动态库构建及八组原生 ABI 检查。
迁移测试在原生 Linux 文件系统实际验证 UID/GID、普通及特殊权限位，并另行交叉编译后在
Windows 原生执行备份替换、检查模式、幂等和拒绝多文档/继承配置的回归。
历史恢复测试采用 DOM 与页面事件替身；本轮未验证真实浏览器 BFCache、真实 CPA 链路、
其他架构动态库或完整发布包。下方早期检查记录不替代本段所列的当前源码验证范围。

2026-12-05 独立复核修复了配置变更时的预占交接、YAML 继承迁移和诊断目标缺失，
并补充删除限制后的宿主重试回归。本轮重新通过 Go 全量测试、竞态检测、vet、模块校验、
44 项 Node 页面逻辑测试、Linux amd64 构建及八组原生 ABI 检查。
原生检查包含删除限制/停用后等待真实 5.6 秒、确认执行占用仍保留到完成的用例。
原审查中对应三项问题及普通删除/重新添加限制的探针也已重跑通过。
本轮未重建 Windows 或其他架构，未重做浏览器视觉验收、真实 CPA 联调或发布打包；
历史平台产物与检查结果不能替代当前源码的这些验证。

2026-12-04 的初始临时调度诊断交付另外重建了 Linux amd64 `.so`，并验证 Go 测试、
竞态检测、vet、43 项 Node 页面测试、原生 ABI 以及真实 Chrome 操作嵌入页面。
浏览器和 ABI 使用本地合成宿主、账号与请求，不是实际 CPA 或供应商链路。
本轮没有重建 Windows DLL，前述历史 DLL 检查不覆盖新诊断功能。
诊断默认关闭，在“并发用量”页展开后按需启用；开启、停止、导出和清空不修改宿主配置。
初始诊断包保持旧调度规则用于收集原因。后续公平调度修复包改为混合池轮转，并保留全部诊断功能；
新版按用户确认的轮询模式，在 CPA 最高优先级组内处理混合账号，
可通过导出的 `scheduler_policy: priority_aware_mixed_round_robin_v1` 区分新版。
公平调度修复的回归、原生 ABI 和报告候选回放结果应以本轮交付验证记录为准，不能沿用旧包校验值。
公平调度修复已完成上述 Go、三轮竞态检测、vet、43 项页面测试、Linux amd64 构建、
原生 ABI、匿名候选回放及 Chrome 1280/320px 验证；诊断功能继续保留。
本轮仍只交付 Linux amd64，新版 Windows DLL 和真实 CPA 更新后的结果没有验证。
旧报告没有 Priority，匿名候选回放采用同级假设；新版优先级行为另外通过构造用例检查。
旧诊断包 `5379e0…` 与诊断前包的独立 128 并发对照均只放行 5，
这不能排除用户报告的真实 CPA 再次超限，需要新的用量记录及宿主生命周期证据。

## Create a release

1. Update the version in `main.go`, `registry.json`, and `README.md`.
2. Migrate the old plugin ID offline as documented in README; never load both libraries.
3. Run the clean-build checks locally:

   ```bash
   go mod tidy
   git diff --exit-code -- go.mod go.sum
   go mod verify
   go test ./...
   go test -race ./...
   go vet ./...
   node --test scripts/account-limits-ui.test.cjs scripts/management-ui.test.cjs
   GOOS=linux GOARCH=amd64 scripts/build-release.sh 0.1.10
   (cd dist && sha256sum --check checksums.txt)
   ```

   For a native-library ABI smoke test without provider traffic, extract the
   built library and run:

   ```bash
   python3 scripts/verify-local-abi.py /absolute/path/to/cpa-account-concurrency-impace.so
   ```

   This verifies serialized lifecycle callbacks and the idle expiry timer. A
   real CPA request/stream integration test is still required before deployment.

4. Commit the release source and push it to `main`.
5. Create and push the matching tag, for example:

   ```bash
   git tag -s v0.1.10 -m "Release v0.1.10"
   git push origin v0.1.10
   ```

The tag-triggered `Release` workflow reruns tests and vetting, then builds the
five CPA Plugin Store required targets on native GitHub-hosted runners:
Linux amd64/arm64, Darwin amd64/arm64, and Windows amd64. A final Linux job
packages each platform library into its store-compatible ZIP, creates one
combined `checksums.txt`, uploads the workflow evidence, and publishes all
release assets. The Actions used by the
workflow are pinned to full commit SHAs.

## Release assets

For version `X.Y.Z`, the release contains:

```text
cpa-account-concurrency-impace_X.Y.Z_linux_amd64.zip
cpa-account-concurrency-impace_X.Y.Z_linux_arm64.zip
cpa-account-concurrency-impace_X.Y.Z_darwin_amd64.zip
cpa-account-concurrency-impace_X.Y.Z_darwin_arm64.zip
cpa-account-concurrency-impace_X.Y.Z_windows_amd64.zip
checksums.txt
```

Each ZIP contains exactly one root-level dynamic library. Linux archives contain
`cpa-account-concurrency-impace.so`, Darwin archives contain
`cpa-account-concurrency-impace.dylib`, and Windows archives contain
`cpa-account-concurrency-impace.dll`.

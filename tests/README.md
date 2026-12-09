# PQ-Chain 测试

本目录保存全部可重复运行的测试脚本、测试方法说明，以及每次完整运行的**原始输出（测试通过的证据）**。

```bash
./tests/run_all.sh                                    # 全部测试，证据写到 tests/evidence/latest/
PQ_EVIDENCE=tests/evidence/$(date +%F) RACE=1 ./tests/run_all.sh   # 含 race 检测，归档到日期目录
ONLY=05 ./tests/run_all.sh                            # 只跑名字包含 05 的脚本
./tests/07_m4_contracts.sh                            # 单独运行某一项
```

依赖：Go ≥ 1.25、curl、python3；02 需要 OpenSSL ≥ 3.5 运行库；08 需要 Node.js ≥ 18（首次运行会从 npm 安装 ethers，可用 `NPM_REGISTRY` 指定镜像）。所有节点都跑在本机 127.0.0.1，端口 18600–18670、31100–31700。

## 目录结构

| 路径 | 内容 |
| --- | --- |
| `lib.sh` | 公共函数：构建、起停节点、JSON-RPC、断言（`check` / `expect_eq` / `expect_ge`）、证据记录 |
| `01_*.sh` … `09_*.sh` | 每项测试一个脚本，可单独运行 |
| `run_all.sh` | 顺序执行全部脚本，生成 `SUMMARY.md` |
| `tools/nodeid` | 辅助工具：打印节点密钥文件对应的节点 ID |
| `evidence/<日期>/` | 一次完整运行的证据（提交进仓库） |
| `.work/` | 运行时临时数据（devnet、链数据库），不提交 |

## 证据怎么看

每个脚本把**执行的每条命令、命令的原始输出、每个断言的结果**带时间戳写入 `evidence/<run>/<脚本名>.log`：

- `[hh:mm:ss] $ 命令` —— 实际执行的命令
- `[hh:mm:ss] PASS: 描述 (实际值)` / `FAIL: 描述: got …, want …` —— 每个检查点
- 最后一行 `RESULT: <脚本名> PASSED|FAILED`

实网类测试还会把所有节点日志复制到 `evidence/<run>/<脚本名>_nodes/`（例如 `v0.log` 里的 `committed block … round=… signers=…`），可以独立复核。`SUMMARY.md` 汇总每项结果、耗时、通过的检查数、git 版本和机器信息。

## 测试项目、方法与步骤

### 01 单元与集成测试（`01_unit.sh`）
**方法**：`go vet` + `go test -v ./...`；`RACE=1` 时再对 consensus / p2p / core 跑 `-race`（race 模式下 SLH-DSA 慢约 25 倍，测试自动把超时放大 25 倍）。
**覆盖**：
- 密码库：签名/验签、错误域、篡改、截断、错误算法；种子派生确定性；keystore。
- 链：转账、手续费、重启持久化；非法区块（无证书、空证书、截断签名、错误 seal、错误 stateRoot、过早时间戳）；非法交易（换公钥、错误 chainId、低价、低于固有 gas）。
- 交易池：排序、nonce 间隔、替换加价、出块后清理。
- 共识：4 验证者全在线 / 1 个离线（换轮）/ 2 个离线（必须停住）；防双签（冲突、回退、重启后冲突）；重启后重发落盘投票、签名被拒也照常超时换轮（预置签名状态、高度中途反复重启）。
- 验证者变更：2/4 票、非验证者批准、错误 epoch 均被拒；3/4 通过后 epoch 末生效；被移除者签名失效；只靠保留的证书跨两次变更同步；篡改同步数据被拒。
- P2P：握手攻击（错误 PSK、不在白名单、错误节点 ID、自连接、重放 Hello、篡改加密帧）；验证者 / 哨兵 / 普通节点 / 后加入节点 / 入侵节点。
- EVM：ERC-20 部署、转账、回滚、事件、Factory 发币；SLH-DSA 预编译（128s / 128f、篡改、跨域）；ecrecover 已禁用。

### 02 密码库正确性与性能（`02_crypto.sh`）
**方法**：
1. 运行 CIRCL 自带的 NIST ACVP 官方向量（keyGen / sigGen / sigVer）。
2. 与 OpenSSL（独立实现）交叉校验：CIRCL 签 → OpenSSL 验、OpenSSL 签 → CIRCL 验，确定性签名逐字节比对。
3. 单线程基准：签名、验签、密钥生成。

### 03 M1：单验证者转账（`03_m1_transfer.sh`）
**步骤**：生成 devnet（1 验证者、2 个账户、5 秒出块）→ 检查块间隔 = 5 秒 → 用 128s 签名转 12.5 PQC → 核对收款余额、出块者手续费 0.000024 → 重启节点，链继续且余额保留 → 透支转账被拒 → 节点日志无 warn/error。

### 04 M2：抗量子 P2P（`04_m2_p2p.sh`）
**拓扑**：2 个验证者（PSK 加密可信链路，BFT）＋ 哨兵（可信链路连验证者）＋ 普通节点（只连哨兵公网端口，开 RPC）＋ 入侵节点（持错误 PSK）。
**步骤**：普通节点同步 → 在普通节点提交转账，验证者 RPC 上看到余额 → 检查链路类型（验证者为 trusted、普通节点为 public）→ 入侵节点连接数 = 0 → 普通节点与验证者同一高度哈希一致。

### 05 M3：7 验证者 BFT 容错（`05_m3_bft_faults.sh`）
**步骤**：7 个验证者全连接 → 头块证书签名数 ≥ 5 → 转账 → 记录每个验证者 CPU / 内存 → 停 2 个：30 秒内仍出块 → 再停 1 个（4/7 < 5）：30 秒内**一块不出**（停住而不分叉）→ 恢复 1 个：45 秒内恢复出块 → 全部恢复：7 个节点在同一高度哈希一致 → 日志中无 EQUIVOCATION。

### 06 M3：实网验证者变更（`06_m3_valset_live.sh`）
**步骤**：4 个验证者，epoch = 10 块 → 生成新验证者的共识密钥（128f）和节点密钥 → `valset-propose` → 3 个验证者 `valset-sign` → `valset-submit` → 生效前仍为 4 个、有 1 个待生效变更 → 过 epoch 边界后变为 5 个、法定票数 4 → 启动新验证者节点 → 它的预提交出现在提交证书里、与其他节点哈希一致、可信链路在链上生效后才被接受。

### 07 M4：合约与 ERC-20（`07_m4_contracts.sh`）
**步骤**（4 个验证者，只用钱包命令）：发行 QSD（100 万）→ 查询 symbol → 转 250.5 → 双方余额 → 透支在发送前报 “insufficient balance” → 部署 TokenFactory 并发行 GLD → 通用部署 PQVerifyDemo → `eth_getCode` / `eth_getLogs`（2 条 Transfer）→ 调用 ecrecover 预编译返回空。

### 08 M5：JS SDK（`08_m5_js_sdk.sh`）
**步骤**：把节点的 Go 签名代码编译成 `pqchain.wasm` → 用 ethers v6 + `PQWallet`：原生转账、ContractFactory 部署 ERC-20、合约调用、ethers 解码事件、回滚原因、JS 里做的 SLH-DSA 签名在链上（预编译）验证通过且篡改被拒、`signMessage` 明确拒绝、`signTransaction` 产物可解码且签名有效。

### 10 存储与归档 / 裁剪模式（`10_storage.sh`）
**步骤**：检查 `--mode pruned` 低于最小保留量（1024 块）、未知模式均被拒绝 → 4 个验证者（归档）+ 1 个裁剪节点（`--mode pruned --history-days 90`）运行约 40 块并发 10 笔转账 → RPC 中已提交区块的 seal 为 null → 停掉验证者 0，用 `tests/tools/dbstat` 按类别统计数据库字节数，算出每个空块的落盘大小（≤ 400 字节为通过）。

### 11 M6 验证者激励（`11_m6_incentives.sh`）
**设置**：4 个验证者，`devnet --bond 100 --epoch-reward 1 --epoch 20 --period 1`（每人保证金 100 PQC，每个 epoch 增发 1 PQC，1 秒出块、20 块一个 epoch）；先等 4 个节点两两建立可信链路，从下一个完整 epoch 开始检查。
**步骤**：创世保证金到位 → 产生手续费 → epoch 1 结算后 4 个验证者都拿到奖励 → epoch 2 停掉验证者 3 约 6 块：它的 epoch 2 奖励为 0、被销毁总额增加，验证者 0 照常拿到 → 用 `tests/tools/doublesign` 模拟验证者 2 在同一高度签两个冲突的预提交，`pqwallet evidence-submit` 提交证据：保证金被罚没 10%（100 → 90 PQC）、状态为 JAILED；重复提交同一证据不会再罚 → 下一次结算时验证者 2 虽然一直在签名也拿不到奖励 → 4 个节点哈希一致。全程用 `pqwallet validator-status` 记录状态表。

### 12 重启活性（`12_restart_liveness.sh`）
**背景**：2026-12-09 devnet7 全体停机重启后停在 10305：重启前各验证者已在 10306/0 投过预投票，防双签状态拒绝重启后的新预投票，引擎既不重发旧票、也不启动超时，整轮永远卡住。
**步骤**：7 个验证者、2 秒出块 → 等验证者 0 进入 prevote/precommit 阶段（已有票落盘）时：全部 SIGINT 停止再启动、全部 SIGKILL 再启动（两次）、杀 2 个、杀 3 个（剩 4/7 不足法定数）→ 每次 60 秒内必须再出 3 块 → 7 个节点哈希一致 → 无 EQUIVOCATION；日志中统计重发的落盘投票与被拒绝的签名次数。单元测试 `consensus/restart_test.go` 覆盖同一问题（预置签名状态的确定性用例 + 4 节点反复高度中途重启）。

### 09 吞吐压测（`09_bench_tps.sh`）
**方法**：7 个验证者、5 秒出块。`cmd/pqbench` 生成 16 个发送账户并注资，**并行预签** 16 × 60 = 960 笔 128s 转账（签名耗时不计入），一次性提交，统计每块交易数、区块大小和持续 TPS；最后检查 7 个节点哈希一致、无双签。可用 `SENDERS` / `TXS` 调整规模（每账户最多 64 笔，受交易池限制）。

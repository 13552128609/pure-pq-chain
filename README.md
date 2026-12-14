# PQ-Chain — 纯抗量子链

全部签名仅使用 NIST FIPS 205 **SLH-DSA**（纯 hash），地址 20 字节兼容 EVM，复用 go-ethereum 的 StateDB / trie / rlp / rpc。

里程碑 M1–M6 已完成（下文按里程碑记录，后面的里程碑可能修改前面的行为，以较新的一节为准）。

浏览器插件钱包（Chrome、Firefox）在单独的仓库 [pure-pq-wallet](https://github.com/13552128609/pure-pq-wallet)：

- [使用手册（带截图）](https://github.com/13552128609/pure-pq-wallet/blob/main/docs/使用手册.md)：安装插件、创建钱包、添加网络、转账、签名、连接 DApp
- [内测安装说明](https://github.com/13552128609/pure-pq-wallet/blob/main/docs/install.md)
- [安装包下载（GitHub Releases）](https://github.com/13552128609/pure-pq-wallet/releases)

## 一键启动本地网络（devnet）

一条命令在本机起一个 7 个验证者的开发网络：首次运行会编译二进制、生成全部密钥和 genesis，然后启动所有验证者并等到出块。

**前提**：Go 1.25+、`python3`、`curl`（脚本用它们查询节点状态）。

```bash
./scripts/devnet.sh start
```

启动成功后会打印各节点状态，例如：

```
node   pid       height   signers   head hash
v0     12345     2        7/7       0x5779f41d7b91dfc4…
...
v6     12357     2        7/7       0x5779f41d7b91dfc4…
```

`signers` 是最新块提交证书里的签名数（7 个验证者至少 5 个才能出块；刚提交的块偶尔显示 6/7，迟到的签名随后会补进证书）。

### 常用命令

| 命令 | 作用 |
| --- | --- |
| `./scripts/devnet.sh start` | 编译（源码没变时跳过）、首次运行时创建网络、启动所有未运行的验证者；网络已存在时从上次的高度继续 |
| `./scripts/devnet.sh status` | 每个节点的进程号、高度、提交证书签名数、链头哈希 |
| `./scripts/devnet.sh logs [i]` | 跟踪验证者 i 的日志（默认 0） |
| `./scripts/devnet.sh attach [i]` | 进入验证者 i 的 JavaScript 控制台（走 IPC，含 `admin`） |
| `./scripts/devnet.sh exec [i] 'JS'` | 在验证者 i 上执行一条语句，如 `exec 0 'admin.peers.length'` |
| `./scripts/devnet.sh stop` | 停止所有验证者，链数据保留 |
| `./scripts/devnet.sh reset` | 停止并删除整个网络（密钥、genesis、链数据） |

### 生成的文件（默认目录 `./devnet7`）

| 路径 | 内容 |
| --- | --- |
| `genesis.json` | 创世文件（chainId 7777） |
| `keystore/UTC--*.json` | 3 个已充值账户，每个 1,000,000 PQC |
| `password.txt` | 所有 keystore 的密码（权限 0600） |
| `validator<i>/` | 验证者 i 的签名密钥（SLH-DSA-128f）和 P2P 节点密钥 `nodekey` |
| `psk.txt` | 验证者之间加密链路的预共享密钥 |
| `v<i>/` | 验证者 i 的链数据，IPC 套接字在 `v<i>/pqnode.ipc` |
| `v<i>.log` | 验证者 i 的日志 |
| `create.log` | 创建网络时的输出（验证者地址、节点 ID、账户地址） |

验证者 i 的 JSON-RPC 是 `http://127.0.0.1:$((8545+i))`，P2P 端口是 `127.0.0.1:$((30300+i))`。

### 试一笔转账

```bash
K=$(ls devnet7/keystore/UTC--* | head -1)
./bin/pqwallet transfer --key "$K" --password-file devnet7/password.txt --to 0x1111111111111111111111111111111111111111 --value 1.5 --wait
./bin/pqwallet balance 0x1111111111111111111111111111111111111111
```

用户账户是 SLH-DSA-128s，签一笔交易约 1–2 秒。其他钱包命令（发 token、部署合约等）见 `./bin/pqwallet`，用法在下文 M4 一节。

### 参数

通过环境变量设置，**只在首次创建网络时生效**（改了要先 `reset`），端口和 `MODE` 例外，每次 `start` 都读取：

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `N` | 7 | 验证者个数 |
| `PERIOD` | 5 | 出块间隔（秒） |
| `EPOCH` | 17280 | epoch 长度（块） |
| `ACCOUNTS` | 3 | 充值账户个数 |
| `BOND` / `EPOCH_REWARD` | 0 / 0 | 验证者保证金 / 每个 epoch 增发的奖励（PQC） |
| `DIR` | `./devnet7` | 网络目录；IPC 路径不能超过 100 字节，目录不要太深 |
| `P2P_BASE` / `HTTP_BASE` | 30300 / 8545 | 端口起点，验证者 i 用起点 + i |
| `MODE` | `archive` | `archive` 归档节点或 `pruned` 裁剪节点 |
| `BUILD` | 0 | 设为 1 强制重新编译 |

例如，在另一组端口上起一个 4 个验证者、1 秒出块的网络，与默认网络并存：

```bash
DIR=./devnet4 N=4 PERIOD=1 P2P_BASE=31300 HTTP_BASE=9545 ./scripts/devnet.sh start
DIR=./devnet4 P2P_BASE=31300 HTTP_BASE=9545 ./scripts/devnet.sh status
```

同一个网络的每条命令都要带上相同的 `DIR` 和端口变量。

### 常见问题

- **“no blocks after …s”**：看 `devnet7/v*.log`。常见原因是端口被占用（换 `P2P_BASE` / `HTTP_BASE`），或 `devnet7` 是旧版本代码创建的（共识规则或同步协议改过之后旧数据可能无法继续）：`reset` 后重新 `start`。
- **停掉单个验证者做容错测试**：`kill "$(cat devnet7/v6.pid)"`；之后 `start` 只会重新启动没在运行的验证者，它会自动同步追上。7 个里停 2 个仍出块，停 3 个停链。
- **testnet / mainnet**：不要用 `devnet.sh`（它在一台机器上生成所有私钥）。每个运营方在自己的机器上用 `scripts/node.sh`，genesis 走下文“启动 devnet / testnet / mainnet”一节的仪式。

## M1 已完成
- `crypto/pq`：SLH-DSA-SHAKE-128s/128f 封装（CIRCL）、地址派生、域分离、Argon2id+AES-256-GCM keystore
- `crypto/pq/osslref`：OpenSSL ≥3.5 交叉校验（`-tags openssl`，双向互验 + 确定性签名逐字节一致）
- `core`：PQ 交易/区块/收据、genesis、原生转账执行、Pebble 持久化、区块验证
- `txpool`：先做廉价检查再验签、nonce 排序、按价格合并、替换需 +10%
- `rpcapi`：eth_* 子集 + `pq_chainInfo` / `pq_getValidators`
- `cmd/pqnode`、`cmd/pqwallet`

## 本地 7 节点网络与控制台（IPC attach）
```bash
./scripts/devnet.sh start              # 一键启动 7 个验证者（首次运行自动生成密钥和 genesis）
./scripts/devnet.sh status             # 各节点高度、头块哈希、证书签名数
./scripts/devnet.sh attach 0           # 进入验证者 0 的 JavaScript 控制台（走 IPC）
./scripts/devnet.sh exec 0 'admin.peers'
./scripts/devnet.sh stop               # 停止（数据保留）；reset 删除全部数据

pqnode attach                          # 连接 ./pqdata/pqnode.ipc；也可以给 IPC 路径或 http://host:port
pqnode attach --exec 'pq.consensusStatus' devnet7/v0/pqnode.ipc
```
- 每个节点默认在 `<datadir>/pqnode.ipc` 打开 IPC（Unix socket，权限 0600，只有节点所属用户能连接）；`--ipcpath` 改路径，`--ipcdisable` 关闭
- IPC 上除 `eth` / `net` / `web3` / `pq` 外，还提供只走本地的管理接口 `admin`：`admin.nodeInfo`、`admin.peers`、`admin.addPeer("0xID@host:port")`、`admin.datadir`；HTTP RPC 不提供 `admin`
- HTTP RPC 的防滥用限制：单个请求最长 `--rpc-timeout`（默认 10s，超时中止 EVM 和日志扫描）、一次批量最多 `--rpc-batch-limit` 条（默认 100，响应合计 25 MB）、`eth_getLogs` 一次最多 10000 个块且最多返回 10000 条、请求体 5 MB；按客户端 IP 限频 `--rpc-rate`（默认每秒 50 次调用，批量按条数计，IPv6 按 /64）+ `--rpc-burst`（默认 200），超出返回 HTTP 429 / `-32005`，`--rpc-rate 0` 关闭。本机（loopback）请求不限频；本机的反向代理需设置 `X-Forwarded-For` 或 `X-Real-IP`，节点会按其中的客户端 IP 限频（只信任来自 loopback 的这两个头）。验证者不建议对公网开放 HTTP RPC
- 控制台基于 go-ethereum 的 console（web3.js，支持 Tab 补全和历史记录），另有 `pq.chainInfo`、`pq.validators`、`pq.validatorStatus`、`pq.consensusStatus`、`pq.getCommitCert(n)`

## 启动 devnet / testnet / mainnet

| 网络 | chainId | genesis 怎么来 | 启动脚本 |
| --- | --- | --- | --- |
| devnet | 7777 | `pqwallet init` 在一台机器上生成全部密钥和 genesis | `./scripts/devnet.sh start`（本机 N 个验证者） |
| testnet | 9999 | 各验证者自己生成密钥，协调人用 `pqwallet genesis` 汇总（私钥不出本机） | 每台机器 `./scripts/node.sh -c node.env start` |
| mainnet | 8888 | 同 testnet | 同 testnet；验证者的 HTTP RPC 必须只监听本机 |

**testnet / mainnet 的 genesis 流程**

```bash
# 1. 每个验证者在自己机器上（初始出块人）
pqwallet new --dir keys --alg SLH-DSA-SHAKE-128f      # 验证者签名密钥（128f）
pqwallet nodekey --out nodekey                        # P2P 节点身份
pqwallet validator-info --key keys/UTC--*.json --nodekey nodekey --out v0.json   # 只含公开信息，交给协调人

# 2. 协调人汇总：验证者 + 初始余额
pqwallet genesis --network testnet --validators v0.json,v1.json,...,v6.json \
    --alloc 0xUSER_ADDRESS=1000000 --alloc-file alloc.json \
    --period 5 --timestamp 1798761600 --out genesis.json   # 打印 genesis hash
pqwallet psk --out psk.txt                              # 验证者之间共享，线下分发

# 3. 每个节点（复制 networks/testnet/node.env.example 为 node.env 并修改）
./scripts/node.sh -c node.env start     # 另有 run / stop / status / logs / attach
```

- `--alloc 地址=数量`（单位 PQC，可重复）或 `--alloc-file`（JSON：`{"0x地址": "数量"}`）把指定用户写入 genesis；同一地址多次出现会累加。`pqwallet init` 也支持这两个参数
- 固定 `--timestamp` 后，相同输入得到相同 genesis hash，任何人都能复核；节点启动日志 `chain loaded ... genesis=0x...` 和 `admin.nodeInfo.genesis` 显示 hash
- `pqwallet genesis` 会检查：验证者必须是 128f、地址与公钥匹配、node ID 不为空、没有重复
- mainnet 必须设置验证者保证金（`--bond` > 0），否则 `pqwallet init` / `pqwallet genesis` 拒绝生成，`pqnode --network mainnet` 拒绝启动
- `node.sh` 用 `--network` 启动，genesis 的 chainId 与网络不符时节点拒绝启动；mainnet 验证者若把 HTTP RPC 开到非本机地址，脚本拒绝启动

## 存储模式：归档节点与裁剪节点
```bash
pqnode --mode archive ...                          # 默认：保留全部区块（归档节点、区块浏览器、RPC 服务）
pqnode --mode pruned --history-days 90 ...         # 裁剪节点：只保留最近 90 天（按 genesis 出块间隔换算）
pqnode --mode pruned --history-blocks 200000 ...   # 或直接指定保留的区块数（覆盖 --history-days，最少 1024）
```
- 已提交区块不再存储提议者的 17 KB seal 签名（提交证书已证明其合法），空块落盘约 250 字节
- 裁剪节点删除过期区块的区块体、收据、交易索引和证书；状态、验证者集合、区块号→哈希索引和 genesis 保留
- 从头同步的节点会通过 Status 消息得知每个对等节点最早保存的块，自动向仍有该历史的节点（归档节点）请求
- 同步先下载区块头再下载区块体：先取从本地链头到下一个锚点（每 128 块或 epoch 末块）的区块头和该锚点的提交证书，校验父哈希链接和证书后整段区块头即已认证；再分批下载区块体，每块与已认证的区块头比对后立即导入，不缓存任何未认证的数据。返回无效区块头 / 证书、与区块头不符的区块体、或超时不应答的对端 30 分钟内不再被选为同步来源（公网节点按 IP、可信节点按节点 ID 记录，重连不解除）；优先选择可信链路的对端

## M6 已完成：验证者激励
- 手续费全部进入手续费池 `0x…fa02`（即 EVM 的 coinbase），不再直接归提议者
- 每块：提议者得到本块手续费的 10%，另加 5% × 区块头 `parentSigners` 位图中收录的签名比例（激励收录父块提交证书）
- 每个 epoch 末：增发 `--epoch-reward` 进入池子；每个验证者最多得到池子的 1/n，按参与度**线性**折算（签了 3/7 的块就拿 3/7，不再有 95% 的门槛：门槛会让一个恶意提议者只靠漏掉别人的签名就让对方拿不到整个 epoch 的奖励；需要时可在 genesis 设 `minParticipationBps` 作为下限）；处于关押期拿不到，< 50% 标记为不活跃；未发出的部分销毁
- 迟到签名补记：区块头的 `LateSigners` 可以为同一 epoch 内、往前最多 8 个高度的祖先块补记尚未计入的 precommit（每块最多 32 个，提议时附带签名证明，验证者逐一验签；同一签名只计一次）。提议者把某个验证者从 `ParentSigners` 中漏掉（或签名晚到）时，后面的诚实提议者会自动补上，因此单个提议者无法通过漏签来克扣他人的参与度。节点为此保留最近 9 个块的提交证书
- 保证金 `--bond`（单位 PQC，默认 0）：genesis 验证者由 genesis 铸造进 `0x…fa03`，新增验证者随 valset 交易存入；被移除后，等到其最后在任 epoch 的双签证据有效期（`evidenceMaxAgeEpochs`，默认 2）结束时才退还（防止先退出再逃避罚没）；在生效前就被移除（同一 epoch 内加入又移除）的验证者没签过任何投票，在当前 epoch 末即退还
- 双签罚没：任何人把同一验证者在同一 (类型, 高度, 轮次) 签的两张冲突投票，或在同一 (高度, 轮次) 签的两个不同提议（只含区块哈希，不含区块本身），作为证据发往 `0x…fa05`（`pqwallet evidence-submit`）：罚没保证金的 `slashBps`（默认 10%），其中 `evidenceRewardBps`（默认 10%）付给提交证据的账户，其余销毁；同一违规只处罚一次；证据须在违规所在 epoch 之后 `evidenceMaxAgeEpochs`（默认 2）个 epoch 内提交
- 关押规则：证据被打包的 epoch 记为 E，验证者在 E 到 E + `jailEpochs`（默认 1）这几个 epoch 的结算中都拿不到 epoch 奖励（默认即 E 和 E+1 两次）；关押期间它**仍在验证者集合中**，照常提议和投票，出块时的手续费分成照付；要把它移出集合，仍需走验证者变更（法定数量的批准签名）
- 以上比例都可在 genesis 的 `rewards` 中配置；`pqwallet init` / `pqwallet genesis` 支持 `--bond`、`--epoch-reward`、`--epoch`
- 钱包与 RPC：`pqwallet validator-status`、`pqwallet evidence-submit`、`pq_getValidatorStatus`
- 测试 `tests/11_m6_incentives.sh`：4 个真实验证者进程，保证金 100 → 双签后 90 并被关押

## M5 已完成：JS SDK、压测、测试套件
- `cmd/pqwasm` → `sdk/js/pqchain.wasm`：把节点自己的 SLH-DSA、keystore、交易编码代码编译成 WebAssembly，JS 与链共用同一份实现
- `sdk/js`（`pqchain-sdk`）：`PQKey`（生成 / 种子 / keystore / 签名）与 `PQWallet`（ethers v6 Signer，可直接用于 `ethers.Contract` / `ContractFactory`）
- `cmd/pqbench`：吞吐压测（预签名后一次性提交，统计每块交易数与 TPS）
- `tests/`：01–09 可重复测试脚本、方法与步骤说明、`evidence/` 下保存每次完整运行的原始输出

```js
import { ethers } from "ethers";
import { loadPQ, PQWallet, PQProvider } from "pqchain-sdk";
await loadPQ();
// PQProvider = ethers.JsonRpcProvider that can also parse PQ transactions and blocks
// (getTransaction / getBlock(n, true)); plain JsonRpcProvider fails on them.
const provider = new PQProvider("http://127.0.0.1:8545");
const wallet = await PQWallet.fromKeystore(keystoreJson, password, provider);
const token = new ethers.Contract(tokenAddr, erc20Abi, wallet);
await (await token.transfer(to, ethers.parseEther("1"))).wait();
```

## M4 已完成：EVM、Solidity、ERC-20
- 交易执行改为 go-ethereum 的状态转换（Cancun 规则），每笔交易额外收 3000 gas 的 SLH-DSA 验签附加费；无 base fee，手续费全部归提议者（M6 起改为进入手续费池，见上文 M6）；EVM 回滚的交易照常上链（status 0）并扣 gas
- 预编译：**移除 ecrecover（0x01）**，调用它返回 `address(0)`；同样移除依赖离散对数 / 配对、会被量子计算机攻破的 bn256（0x06–0x08）和 KZG（0x0a），调用这些地址按空账户处理、返回空数据；保留 sha256、ripemd160、identity、modexp、blake2f（注意：用 modexp 实现的 RSA 验签同样不抗量子）；新增 **SLH-DSA 验签预编译 `0x…0901`**（输入 `alg ‖ 32 字节消息 ‖ 公钥 ‖ 签名`，域 `PQCHAIN/EVM/v1/<chainId>`（绑定链 ID，devnet / testnet / mainnet 之间的签名互不通用；JS SDK 用 `domainEVM(chainId)`）；128s 40k gas、128f 100k gas）
- 合约（`contracts/src`，solc 0.8.28 编译产物内嵌进钱包）：`PQToken`（ERC-20，不含依赖 ecrecover 的 permit）、`TokenFactory`、`PQVerify` 库 + `PQVerifyDemo`
- RPC：`eth_call`（含回滚原因）、`eth_estimateGas`、`eth_getCode`、`eth_getStorageAt`、`eth_getLogs`；收据带 logs / contractAddress / logsBloom
- 钱包：`pqwallet deploy`、`pqwallet token deploy|factory|create|transfer|balance|info`

```bash
pqwallet token deploy  --key K.json --name "Quantum Safe Dollar" --symbol QSD --supply 1000000
pqwallet token transfer --key K.json --token 0x... --to 0x... --amount 250.5
pqwallet token balance --token 0x... 0xHOLDER
```
重新编译合约：`cd contracts && npm install && npm run build`。

## M3 已完成：BFT 共识（Tendermint 式）
- `consensus`：Propose → Prevote → Precommit → Commit，锁定规则、超时换轮、f+1 跳轮；7 个验证者容忍 2 个故障（法定 5 票）
- 防双签签名器：签名前比较（高度、轮次、阶段），先 fsync 落盘再放出签名（`<datadir>/signstate.json`）
- 提交证书：区块哈希之外单独存储；只永久保留锚点（每 128 块 + epoch 末块）与最新块的证书，同步时靠 parentHash 证明中间块
- 验证者变更：系统交易（to = `0x…fa01`），需当前集合 ≥ 2/3 的 SLH-DSA 批准签名，在 epoch 末生效；`pqwallet valset-propose / valset-sign / valset-submit`
- P2P 可信白名单直接取自链上验证者集合的节点 ID（无需手工分发），共识消息只在验证者间传播
- RPC：`pq_getValidators`、`pq_consensusStatus`、`pq_getCommitCert`

实网（7 验证者，本机 i7-6700HQ）：5 秒一块、每块证书 85.5 KB；每个验证者约 11% 单核 CPU；停 2 个继续出块，停 3 个链停住，恢复后自动继续，无分叉。

## M2 已完成：抗量子 P2P（方案 C，零格密码）
- `p2p`：长度前缀帧 + 两种链路
  - **可信链路**（验证者↔验证者、验证者↔哨兵）：Hello 先用 HMAC-SHA3(PSK) 认证 → 发起方先用 SLH-DSA 节点密钥签握手记录、响应方验证后再签 → 会话密钥 HKDF-SHA3(PSK, 记录) → AES-256-GCM
  - **公网链路**：明文，依赖交易签名 / 区块 seal 保证内容可信
- 区块同步（GetBlocks 批量下载）、NewBlock / Txs 广播、定期 Status
- `pqwallet nodekey` / `pqwallet psk`；`devnet` 自动生成节点密钥与 PSK

### 多节点示例
```bash
# 验证者 0（只接受白名单里的可信节点）
pqnode --datadir v0 --genesis devnet/genesis.json --validator-key devnet/validator0/UTC--*.json \
  --password-file devnet/password.txt --nodekey devnet/validator0/nodekey --psk-file devnet/psk.txt \
  --trusted-ids <验证者1节点ID>,<哨兵节点ID> --p2p 0.0.0.0:31000
# 哨兵：可信链路连验证者，公网端口对外
pqnode --datadir sentry --genesis devnet/genesis.json --psk-file devnet/psk.txt \
  --peers <验证者0节点ID>@host:31000 --p2p 0.0.0.0:31002
# 普通节点：公网连哨兵
pqnode --datadir full --genesis devnet/genesis.json --peers sentry-host:31002
```

## 快速开始
```bash
go build -o bin/ ./cmd/...
./bin/pqwallet init --out devnet --validators 1 --accounts 2 --period 5
./bin/pqnode --datadir devnet/data --genesis devnet/genesis.json \
  --validator-key devnet/validator0/UTC--*.json --password-file devnet/password.txt
./bin/pqwallet transfer --key devnet/keystore/<file>.json --password-file devnet/password.txt \
  --to 0x... --value 1.5 --wait
./bin/pqwallet balance 0x...
```

## 测试
```bash
go test ./...
go test ./crypto/pq/ -run ACVP -v              # NIST ACVP（FIPS 205）向量，经本链 crypto/pq 的函数逐字节比对
go test -tags openssl ./crypto/pq/osslref/     # 需要 OpenSSL >= 3.5 运行库
go test -run xxx -bench . ./crypto/pq/
./tests/run_all.sh                             # 01–11 全部测试（RACE=1 含竞态检测），见 tests/README.md
```

## 实测性能（i7-6700HQ）
| | 签名 | 验签 | 签名大小 |
|---|---|---|---|
| SLH-DSA-SHAKE-128s（用户） | ~1.35 s | ~1.4 ms | 7,856 B |
| SLH-DSA-SHAKE-128f（验证者） | ~65 ms | ~3.8 ms | 17,088 B |

7 验证者实网（2026-12-05）：持续 56.5 TPS，单块最多 528 笔转账（约 4 MB）。

## 参数
- 网络与 chainId：devnet = 7777、testnet = 9999、mainnet = 8888。`pqwallet init --network testnet ...` 生成对应 chainId 的 genesis（`pqwallet devnet` 是 `init` 的别名，旧脚本照用）（默认 devnet；同时给 `--chainid` 时必须一致）；`pqnode --network mainnet ...` 会在 genesis 的 chainId 不符时拒绝启动，防止拿错 genesis；`pq_chainInfo` 返回 `network` 字段（不在表中的为 `custom`）
- 转账 gas = 21000 + 3000（SLH-DSA 验签附加）= 24000
- 区块上限 4 MB（含签名），单笔交易上限 256 KB
- 区块 gas 上限默认 30,000,000，最低 gas 价格默认 1 gwei，无 base fee
- 默认出块间隔 5 秒、epoch 17,280 块（约 1 天）；验证者上限 64 个，法定票数 ⌊2n/3⌋+1
- 交易池：每账户 64 笔 / 4 MB、总计 8,192 笔 / 64 MB；有 nonce 空缺、暂不能执行的交易每账户最多 16 笔，3 小时后丢弃；账户余额须够支付其全部待处理交易；池满时出价更高的交易挤掉其他账户最便宜的交易；替换需加价 10%

// End-to-end: drive a running PQ-Chain node with ethers v6 + PQWallet.
//   PQ_RPC=http://127.0.0.1:8545 PQ_KEYSTORE=path PQ_PASSWORD=... node test/sdk.test.js
import fs from "node:fs";
import assert from "node:assert/strict";
import { ethers } from "ethers";
import { loadPQ, PQWallet, PQKey, PQProvider, ALG_128S, ALG_ID, decodeTransaction } from "../index.js";

const RPC = process.env.PQ_RPC ?? "http://127.0.0.1:8545";
const art = (n) => JSON.parse(fs.readFileSync(new URL(`../../../contracts/build/${n}.json`, import.meta.url)));
const step = (s) => console.log(`- ${s}`);

await loadPQ();
const provider = new ethers.JsonRpcProvider(RPC, undefined, { staticNetwork: true, pollingInterval: 1000 });
const wallet = await PQWallet.fromKeystore(fs.readFileSync(process.env.PQ_KEYSTORE, "utf8"), process.env.PQ_PASSWORD, provider);
const net = await provider.getNetwork();
step(`connected chainId=${net.chainId} as ${wallet.address}, balance ${ethers.formatEther(await provider.getBalance(wallet.address))} PQC`);

// 1. Native coin transfer through the ethers Signer interface.
const bob = ethers.Wallet.createRandom().address; // just an address
let t = Date.now();
const tx1 = await wallet.sendTransaction({ to: bob, value: ethers.parseEther("1.25") });
const r1 = await tx1.wait();
assert.equal(r1.status, 1);
assert.equal(await provider.getBalance(bob), ethers.parseEther("1.25"));
step(`native transfer ok in block ${r1.blockNumber} (${Date.now() - t} ms incl. SLH-DSA signing)`);

// 1b. Reading PQ transactions and blocks back: plain ethers.JsonRpcProvider
// cannot parse them (no v/r/s, an 8 KB "signature", no difficulty); PQProvider can.
const reader = new PQProvider(RPC, undefined, { staticNetwork: true });
const got = await reader.getTransaction(tx1.hash);
assert.equal(got.from.toLowerCase(), wallet.address.toLowerCase());
assert.equal(got.value, ethers.parseEther("1.25"));
const blk = await reader.getBlock(r1.blockNumber, true);
assert.ok(blk.prefetchedTransactions.some((x) => x.hash === tx1.hash));
const rawTx = await reader.send("eth_getTransactionByHash", [tx1.hash]);
assert.equal(rawTx.signature, undefined);
if (rawTx.pqSignature !== undefined) assert.ok(rawTx.pqSignature.length > 1000);
await assert.rejects(provider.getTransaction(tx1.hash)); // the gap PQProvider closes
step(`PQProvider reads the transaction and block back (sigAlg ${rawTx.sigAlg})`);

// 2. Deploy an ERC-20 with ContractFactory.
const T = art("PQToken");
const factory = new ethers.ContractFactory(T.abi, T.bin, wallet);
t = Date.now();
const token = await factory.deploy("JS Token", "JST", ethers.parseEther("1000"), wallet.address);
await token.waitForDeployment();
const tokenAddr = await token.getAddress();
step(`ERC-20 deployed at ${tokenAddr} (${Date.now() - t} ms)`);
assert.equal(await token.symbol(), "JST");

// 3. Contract write + read + events.
const tx2 = await token.transfer(bob, ethers.parseEther("42.5"));
const r2 = await tx2.wait();
assert.equal(await token.balanceOf(bob), ethers.parseEther("42.5"));
const evs = await token.queryFilter(token.filters.Transfer(wallet.address, bob), 0, "latest");
assert.equal(evs.length, 1);
assert.equal(evs[0].args.value, ethers.parseEther("42.5"));
step(`token.transfer ok (gas ${r2.gasUsed}), Transfer event decoded by ethers`);

// 4. Revert reasons surface through ethers.
await assert.rejects(token.transfer(bob, ethers.parseEther("1000000")), /insufficient balance/);
step("revert reason surfaced: ERC20: insufficient balance");

// 5. Post-quantum signature verified inside a contract (PQVerify precompile).
const D = art("PQVerifyDemo");
const demo = await new ethers.ContractFactory(D.abi, D.bin, wallet).deploy();
await demo.waitForDeployment();
const signer = PQKey.generate(ALG_128S);
const { hash, signature } = await new PQWallet(signer, provider).signTextForContract("pay 100 QSD to bob");
assert.equal(await demo.check(ALG_ID[ALG_128S], hash, signer.publicKey, signature), true);
const bad = signature.slice(0, -2) + (signature.endsWith("00") ? "01" : "00");
assert.equal(await demo.check(ALG_ID[ALG_128S], hash, signer.publicKey, bad), false);
const otherChain = signer.signForContract(hash, 9999n === net.chainId ? 8888n : 9999n);
assert.equal(await demo.check(ALG_ID[ALG_128S], hash, signer.publicKey, otherChain), false);
step("SLH-DSA signature made in JS verified on chain; tampered one and one for another chain id rejected");

// 6. ECDSA-only APIs are refused explicitly.
await assert.rejects(wallet.signMessage("hi"), /ECDSA/);
// Raw tx from signTransaction decodes and verifies.
const raw = await wallet.signTransaction({ to: bob, value: 1n });
assert.equal(decodeTransaction(raw).validSignature, true);
step("signMessage refused (no ECDSA); signTransaction raw decodes with valid SLH-DSA signature");

console.log("ALL SDK TESTS PASSED");
process.exit(0);

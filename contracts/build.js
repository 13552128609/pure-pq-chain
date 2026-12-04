// Compiles src/*.sol with solc-js and writes build/<Contract>.json {abi, bin}.
const fs = require("fs");
const path = require("path");
const solc = require("solc");

const srcDir = path.join(__dirname, "src");
const sources = {};
for (const f of fs.readdirSync(srcDir)) {
  if (f.endsWith(".sol")) sources[f] = { content: fs.readFileSync(path.join(srcDir, f), "utf8") };
}
const input = {
  language: "Solidity",
  sources,
  settings: {
    evmVersion: "cancun",
    optimizer: { enabled: true, runs: 200 },
    outputSelection: { "*": { "*": ["abi", "evm.bytecode.object", "evm.deployedBytecode.object"] } },
  },
};
const out = JSON.parse(solc.compile(JSON.stringify(input), { import: (p) => ({ contents: fs.readFileSync(path.join(srcDir, p), "utf8") }) }));
let failed = false;
for (const e of out.errors || []) {
  console.error(e.formattedMessage);
  if (e.severity === "error") failed = true;
}
if (failed) process.exit(1);
fs.mkdirSync(path.join(__dirname, "build"), { recursive: true });
for (const file of Object.keys(out.contracts)) {
  for (const [name, c] of Object.entries(out.contracts[file])) {
    if (!c.evm.bytecode.object || name === "PQVerify") continue; // internal library: nothing to deploy
    fs.writeFileSync(path.join(__dirname, "build", name + ".json"),
      JSON.stringify({ contract: name, compiler: "solc " + solc.version(), abi: c.abi, bin: "0x" + c.evm.bytecode.object }, null, 2));
    console.log("built", name, (c.evm.bytecode.object.length / 2) + " bytes");
  }
}

import gzip, json, sys
src, out = sys.argv[1], sys.argv[2]
P = {"SLH-DSA-SHAKE-128s", "SLH-DSA-SHAKE-128f"}
def load(n): return json.load(gzip.open(f"{src}/{n}.json.gz"))
def results(n):
    return {(g["tgId"], t["tcId"]): t for g in load(n)["testGroups"] for t in g["tests"]}
o = {"source": "NIST ACVP-Server v1.1.0.38 gen-val/json-files SLH-DSA-{keyGen,sigGen,sigVer}-FIPS205, via github.com/cloudflare/circl v1.6.5 sign/slhdsa/testdata; filtered to SHAKE-128s/128f, external interface, pure mode",
     "keyGen": [], "sigGen": [], "verify": []}
r = results("keyGen_results")
for g in load("keyGen_prompt")["testGroups"]:
    if g["parameterSet"] not in P: continue
    for t in g["tests"]:
        x = r[(g["tgId"], t["tcId"])]
        o["keyGen"].append({"tgId": g["tgId"], "tcId": t["tcId"], "parameterSet": g["parameterSet"],
            "skSeed": t["skSeed"], "skPrf": t["skPrf"], "pkSeed": t["pkSeed"], "sk": x["sk"], "pk": x["pk"]})
r = results("sigGen_results")
for g in load("sigGen_prompt")["testGroups"]:
    if g["parameterSet"] not in P or g["signatureInterface"] != "external" or g.get("preHash") != "pure": continue
    for t in g["tests"]:
        o["sigGen"].append({"tgId": g["tgId"], "tcId": t["tcId"], "parameterSet": g["parameterSet"],
            "deterministic": g["deterministic"], "sk": t["sk"], "message": t["message"],
            "context": t.get("context", ""), "additionalRandomness": t.get("additionalRandomness", ""),
            "signature": r[(g["tgId"], t["tcId"])]["signature"]})
r = results("verify_results")
for g in load("verify_prompt")["testGroups"]:
    if g["parameterSet"] not in P or g["signatureInterface"] != "external" or g.get("preHash") != "pure": continue
    for t in g["tests"]:
        o["verify"].append({"tgId": g["tgId"], "tcId": t["tcId"], "parameterSet": g["parameterSet"],
            "pk": t["pk"], "message": t["message"], "context": t.get("context", ""), "signature": t["signature"],
            "testPassed": r[(g["tgId"], t["tcId"])]["testPassed"]})
with gzip.GzipFile(out, "wb", mtime=0) as f:
    f.write(json.dumps(o, indent=1).encode())
print({k: len(v) for k, v in o.items() if isinstance(v, list)})
print("passed counts:", sum(v["testPassed"] for v in o["verify"]), "of", len(o["verify"]))

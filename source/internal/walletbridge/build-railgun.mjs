// Bundles the Railgun engine for the wallet bridge page (DA-52).
// Node built-ins map to browser polyfills or an empty module. The Railgun WASM helpers
// map to the empty module so the engine uses its JavaScript fallbacks, which need no
// extra network load.
import * as esbuild from "esbuild";
import { createRequire } from "module";
import { fileURLToPath } from "url";

const require = createRequire(import.meta.url);
const empty = fileURLToPath(new URL("./web/shim/empty.cjs", import.meta.url));

// The engine gives one eth_getLogs read 5 s, then abandons it (without cancelling it)
// and retries, up to 30 times. On an RPC that answers log queries in more than 5 s, a
// sync never advances and each retry adds load. Give a read 60 s instead. The build
// fails if the engine source no longer has the expected line.
const scanTimeoutPatch = {
  name: "railgun-scan-timeout",
  setup(build) {
    build.onLoad({ filter: /@railgun-community[\\/]engine[\\/]dist[\\/]contracts[\\/]railgun-smart-wallet[\\/]V[23][\\/](railgun-smart-wallet|poseidon-merkle-accumulator)\.js$/ }, async (args) => {
      const fs = await import("fs/promises");
      const src = await fs.readFile(args.path, "utf8");
      const from = "const EVENTS_SCAN_TIMEOUT = 5000;";
      if (!src.includes(from)) throw new Error(`railgun-scan-timeout: ${args.path} changed`);
      return {
        contents: src
          .replace(from, "const EVENTS_SCAN_TIMEOUT = 60000;")
          .replace("'getLogs request timed out after 5 seconds.'", "'getLogs request timed out after 60 seconds.'"),
        loader: "js",
      };
    });
  },
};

// The Sepolia indexer lists only the second of the two Railgun transactions in
// 0x4b78372a9f06a8ab7ccb8a02373d279fc385515139c6ef157d2fe79ee147e932 (block 11816741),
// but its verification hash covers both. The engine then rejects that record, clears ten
// records and stops, on every sync, so its TXID tree never passes index 4188 and it never
// builds a Proof of Innocence for later transactions. The POI node's tree has the same gap,
// so accepting the indexer's record keeps the two trees equal. Only this one hash on Sepolia
// is accepted; any other mismatch still stops the sync. The build fails if the engine
// source no longer has the expected lines.
const SEPOLIA_GAP_HASH = "0x39dc4b897e3739eb2793437d1e272514314e08dc9e494d859da6a058d005ada8";
const sepoliaTxidGapPatch = {
  name: "railgun-sepolia-txid-gap",
  setup(build) {
    build.onLoad({ filter: /@railgun-community[\\/]engine[\\/]dist[\\/]railgun-engine\.js$/ }, async (args) => {
      const fs = await import("fs/promises");
      const src = await fs.readFile(args.path, "utf8");
      const check = "if (expectedVerificationHash !== verificationHash) {";
      const chainOn = "previousVerificationHash = expectedVerificationHash;";
      if (src.split(check).length !== 2 || src.split(chainOn).length !== 2) {
        throw new Error(`railgun-sepolia-txid-gap: ${args.path} changed`);
      }
      return {
        contents: src
          .replace(check, `if (expectedVerificationHash !== verificationHash && !(chain.id === 11155111 && verificationHash === "${SEPOLIA_GAP_HASH}")) {`)
          // Equal to the expected hash except at the accepted gap, where the next record chains on from the indexer's.
          .replace(chainOn, "previousVerificationHash = verificationHash;"),
        loader: "js",
      };
    });
  },
};

// railgunOptions are the esbuild options of the Railgun bundle. list-bundled.mjs reads the
// same options to list the packages that the bundle holds.
export function railgunOptions(entry, outfile) {
  return {
    plugins: [scanTimeoutPatch, sepoliaTxidGapPatch],
    entryPoints: [entry],
    bundle: true,
    format: "iife",
    target: "es2022",
    platform: "browser",
    outfile,
    logLevel: "warning",
    minify: true,
    legalComments: "eof",
    define: { "process.env.NODE_DEBUG": "false", global: "globalThis" },
    inject: [fileURLToPath(new URL("./web/shim/node-globals.js", import.meta.url))],
    alias: {
      crypto: require.resolve("crypto-browserify"),
      stream: require.resolve("stream-browserify"),
      path: require.resolve("path-browserify"),
      "@railgun-community/curve25519-scalarmult-wasm": empty,
      "@railgun-community/poseidon-hash-wasm": empty,
      fs: empty, os: empty, url: empty, http: empty, https: empty, zlib: empty, net: empty, tls: empty,
      worker_threads: empty, readline: empty, constants: empty, child_process: empty,
    },
  };
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const [entry, outfile] = process.argv.slice(2);
  await esbuild.build(railgunOptions(entry, outfile));
}

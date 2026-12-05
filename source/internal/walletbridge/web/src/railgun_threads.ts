// The bridge pages' CSP allows no workers. A Worker that ffjavascript starts there never
// answers, so a multi-threaded curve waits forever. groth16.verify always asks for one,
// because snarkjs gives it no options, so every private transfer stopped at 99%: the proof
// was computed and the check that follows never finished. Without a Worker constructor,
// ffjavascript builds every curve single-threaded (buildThreadManager), for proofs and checks.

// disableWorkers hides the Worker constructor of g, own property or inherited.
export function disableWorkers(g: object): void {
  Object.defineProperty(g, "Worker", { value: undefined, configurable: true, writable: true });
}

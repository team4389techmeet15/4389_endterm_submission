import { useId } from "preact/hooks";

export function MainnetCopySetup({ port, restarted }: { port: number; restarted: boolean }) {
  const heading = useId();
  return (
    <section class="card card-pad" aria-labelledby={heading}>
      <h3 class="card-title" id={heading}>Add the mainnet copy to MetaMask</h3>
      <p class="field-help">This copy runs on your Mac. Its ETH and tokens are test funds with no real value.</p>
      <ol class="setup-steps">
        <li>In MetaMask, open the network menu and add a network by hand. If you already added the local test network, reuse that entry and check these values.</li>
        <li>Network name: <span class="mono">Mainnet copy (test)</span></li>
        <li>RPC URL: <span class="mono">http://127.0.0.1:{port}</span></li>
        <li>Chain ID: <span class="mono">31337</span></li>
        <li>Currency symbol: <span class="mono">ETH</span></li>
        <li>Save the network, then switch MetaMask to it.</li>
      </ol>
      <p class="field-help">Batches send transactions one at a time on this network.</p>
      {restarted && (
        <p class="field-help" role="status">
          Access Layer started a fresh copy. Switch the MetaMask extension to this test network, open Developer tools
          in Settings, and select Delete activity and nonce data.
        </p>
      )}
    </section>
  );
}

// What each settings field is for, shown by its info button. Written for a
// user who is not a developer: what the field does, whether it is required,
// and what to enter.
//
// Ported from PR #10 (frontend/src/views/fieldInfo.tsx), settings keys only.
// The keys for the removed "Use for new chats" and "Make this the active RPC"
// controls, and the keys for grants, fees and wallet watching, are left out.
// `network` is new: it sits beside the Network heading.

export const fieldInfo = {
  localPrivacy: <>
    <p>A privacy model on this Mac replaces names and other private details with handles such as [PERSON_1] before the model sees your message.</p>
    <p>Chats with hosted models always use it. For a model on this Mac it is optional.</p>
  </>,
  modelProvider: <>
    <p>Required. Where the AI model runs.</p>
    <p>"On this Mac" providers (Ollama, LM Studio, llama.cpp) keep your chats on your computer. The app must be installed and running.</p>
    <p>"Hosted" providers run the model on their servers. They need an account and an API key, and your messages are sent to them.</p>
  </>,
  modelBaseUrl: <>
    <p>Required. The address of the model server.</p>
    <p>For an app on this Mac, keep the default unless you changed its port (Ollama uses http://127.0.0.1:11434/v1). For a hosted provider, use the API address from its documentation.</p>
    <p>Use https, or http only for 127.0.0.1 or [::1].</p>
  </>,
  modelApiKey: <>
    <p>Required for hosted providers. The secret key from your provider's dashboard.</p>
    <p>You type it into a macOS secure prompt, so this window never sees it. It is saved in your login Keychain when you activate the connection.</p>
  </>,
  modelId: <>
    <p>Required. The exact name of the model to use, such as qwen2.5:7b for Ollama.</p>
    <p>Press Check connection to list the models the server offers, then pick one from the suggestions.</p>
  </>,
  connectionName: <>
    <p>Optional. A label you choose, shown in the model picker and Settings. It does not change which model is used.</p>
  </>,
  streaming: <>
    <p>Optional. On: replies appear word by word as they are generated. Off: each reply arrives in one piece.</p>
    <p>On by default for servers on this Mac. Off by default for hosted providers, because the size and timing of streamed packets can reveal something about the reply to anyone watching the network.</p>
  </>,
  network: <>
    <p>Required to read balances and make payments. The Ethereum test network that the assistant reads from. Ethereum mainnet (real money) is refused.</p>
    <p>The public Sepolia endpoint (publicnode.com) needs no account and no address. You can also use an address from Infura or Alchemy that includes your API key: you type it into a macOS secure prompt, and it is stored in your login Keychain.</p>
    <p>The local test network is a private chain on this Mac. Its ETH has no value.</p>
  </>,
  rpcNetwork: <>
    <p>Required. The Ethereum network this connection is for.</p>
    <p>Sepolia is the public test network: its ETH is free from faucets and has no value. Local Anvil is a private chain on this Mac, for developers. Ethereum mainnet (real money) is refused.</p>
  </>,
  rpcName: <>
    <p>Optional. A label you choose, shown in the list of network connections.</p>
  </>,
  rpcUrl: <>
    <p>Required. The address of an Ethereum node provider for this network. Access Layer reads balances and transactions through it.</p>
    <p>A free one for Sepolia that needs no account: https://ethereum-sepolia-rpc.publicnode.com. You can also use a URL from Infura or Alchemy that includes your API key.</p>
    <p>You type it into a macOS secure prompt, and it is stored in your login Keychain.</p>
  </>,
  walletBrowser: <>
    <p>Needed to connect a wallet. The browser where your wallet extension (such as MetaMask) is installed. Connect and Switch open a page there for your wallet to answer.</p>
    <p>Automatic uses the first browser listed.</p>
  </>,
};

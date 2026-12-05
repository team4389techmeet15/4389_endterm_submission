"use strict";
(() => {
  // ../../frontend/src/lib/onboardingBackground.ts
  var SVG_NS = "http://www.w3.org/2000/svg";
  var RING_SCALES = [0.62, 0.78, 0.96, 1.16, 1.4, 1.68];
  function startOnboardingBackground(lines, glow) {
    let ctx = null;
    try {
      ctx = glow.getContext("2d");
    } catch {
    }
    const reduced = matchMedia("(prefers-reduced-motion: reduce)");
    let rings = [];
    let dpr = 1;
    let frame = 0;
    let previous = 0;
    function element(tag, attributes) {
      const node = document.createElementNS(SVG_NS, tag);
      for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
      return node;
    }
    function rebuild() {
      const width = innerWidth, height = innerHeight;
      const cx = width / 2, cy = height / 2, base = Math.min(width, height);
      lines.setAttribute("viewBox", `0 0 ${width} ${height}`);
      const defs = element("defs", {});
      const filter = element("filter", { id: `${lines.id}-soft`, x: "-10%", y: "-10%", width: "120%", height: "120%" });
      filter.append(element("feGaussianBlur", { stdDeviation: "3" }));
      defs.append(filter);
      const crisp = element("g", {});
      const halo = element("g", { class: "halo", filter: `url(#${lines.id}-soft)` });
      const paths = RING_SCALES.map((scale, i) => {
        const a = base * scale / 2, r = base * scale * 0.3;
        const path = element("path", {
          "data-ring": String(i),
          transform: `translate(${cx} ${cy}) rotate(45)`,
          d: `M${-a + r} ${-a}H${a - r}Q${a} ${-a} ${a} ${-a + r}V${a - r}Q${a} ${a} ${a - r} ${a}H${-a + r}Q${-a} ${a} ${-a} ${a - r}V${-a + r}Q${-a} ${-a} ${-a + r} ${-a}Z`,
          "stroke-opacity": (1 - i * 0.12).toFixed(2)
        });
        crisp.append(path);
        return path;
      });
      for (const direction of [-1, 1]) crisp.append(element("line", {
        x1: String(cx - base * direction),
        y1: String(cy - base),
        x2: String(cx + base * direction),
        y2: String(cy + base)
      }));
      halo.append(...Array.from(crisp.children, (child) => child.cloneNode(true)));
      lines.replaceChildren(defs, halo, crisp);
      rings = paths.map((path, i) => {
        const length = path.getTotalLength();
        const points = Array.from({ length: 721 }, (_, n) => {
          const p = path.getPointAtLength(length * n / 720);
          return { x: cx + (p.x - p.y) * Math.SQRT1_2, y: cy + (p.x + p.y) * Math.SQRT1_2 };
        });
        return { length, points, position: length * (i * 0.37 % 1), direction: i % 2 ? -1 : 1, speed: 46 + i * 9 };
      });
      dpr = Math.min(2, devicePixelRatio || 1);
      glow.width = Math.round(width * dpr);
      glow.height = Math.round(height * dpr);
      previous = 0;
    }
    function point(ring, position) {
      const f = (position % ring.length + ring.length) % ring.length / ring.length * 720;
      const n = Math.floor(f), mix = f - n;
      const a = ring.points[n], b = ring.points[Math.min(720, n + 1)];
      return { x: a.x + (b.x - a.x) * mix, y: a.y + (b.y - a.y) * mix };
    }
    function draw(now) {
      frame = 0;
      if (!ctx) return;
      const light = document.documentElement.dataset.theme === "light";
      const rgb = light ? "22,104,255" : "90,150,255";
      const dt = previous ? Math.min(0.05, (now - previous) / 1e3) : 1 / 60;
      previous = now;
      ctx.setTransform(1, 0, 0, 1, 0, 0);
      ctx.clearRect(0, 0, glow.width, glow.height);
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.lineCap = "butt";
      ctx.lineJoin = "round";
      for (const ring of rings) {
        ring.position += ring.direction * ring.speed * dt;
        let last = point(ring, ring.position);
        for (let n = 1; n <= 140; n++) {
          const fraction = n / 140;
          const next = point(ring, ring.position - ring.direction * ring.length * 0.2 * fraction);
          const alpha = Math.pow(1 - fraction, 1.6) * (light ? 0.13 : 0.2);
          ctx.beginPath();
          ctx.moveTo(last.x, last.y);
          ctx.lineTo(next.x, next.y);
          ctx.strokeStyle = `rgba(${rgb},${(alpha * 0.35).toFixed(3)})`;
          ctx.lineWidth = 6;
          ctx.stroke();
          ctx.strokeStyle = `rgba(${rgb},${alpha.toFixed(3)})`;
          ctx.lineWidth = 1.4;
          ctx.stroke();
          last = next;
        }
      }
      frame = requestAnimationFrame(draw);
    }
    function stop() {
      cancelAnimationFrame(frame);
      frame = 0;
      previous = 0;
    }
    function sync() {
      stop();
      if (!ctx) return;
      if (!document.hidden && !reduced.matches) frame = requestAnimationFrame(draw);
      else ctx.clearRect(0, 0, glow.width, glow.height);
    }
    rebuild();
    sync();
    const resize = () => {
      rebuild();
      sync();
    };
    window.addEventListener("resize", resize);
    document.addEventListener("visibilitychange", sync);
    reduced.addEventListener("change", sync);
    window.addEventListener("pagehide", stop);
    window.addEventListener("pageshow", sync);
    return () => {
      stop();
      window.removeEventListener("resize", resize);
      document.removeEventListener("visibilitychange", sync);
      reduced.removeEventListener("change", sync);
      window.removeEventListener("pagehide", stop);
      window.removeEventListener("pageshow", sync);
    };
  }

  // web/src/background.ts
  function startWalletBackground() {
    const svg = document.querySelector("#wallet-background-lines");
    const canvas = document.querySelector("#wallet-background-glow");
    if (svg && canvas) startOnboardingBackground(svg, canvas);
  }

  // web/src/defi.ts
  var CALL_KINDS = [
    "erc20_approve",
    "weth_deposit",
    "weth_withdraw",
    "uniswap_v3_exact_in",
    "uniswap_v3_exact_out",
    "uniswap_v2_eth_for_tokens",
    "uniswap_v2_tokens_for_eth",
    "aave_supply",
    "aave_withdraw",
    "aave_borrow",
    "aave_repay",
    "lido_submit",
    "lido_stake_wrap",
    "wsteth_wrap",
    "wsteth_unwrap",
    "rocketpool_deposit",
    "lighter_create_order",
    "lighter_cancel_all_orders",
    "lighter_withdraw",
    "flash_deploy_receiver",
    "flash_arbitrage",
    "op_deposit_eth",
    "arbitrum_retryable",
    "cctp_burn_with_hook",
    "v3_mint",
    "v3_increase",
    "v3_decrease_collect",
    "v3_collect",
    "v3_burn"
  ];
  var ROLES = [
    "weth",
    "uniswap_v3_router",
    "uniswap_v2_router",
    "aave_pool",
    "steth",
    "wsteth",
    "rocket_deposit_pool",
    "lighter_messaging",
    "flash_create2_deployer",
    // The sender's own flash receiver. Go derives it from the pinned deployer and the sender
    // (CREATE2); the page has no keccak, so it cannot pin it (rolesPinned).
    "flash_receiver",
    "canonical_bridge",
    "arbitrum_inbox",
    "cctp_messenger",
    "uniswap_v3_positions"
  ];
  var ROLE_TOKENS = { weth: "WETH", steth: "stETH", wsteth: "wstETH" };
  var PINNED_ROLES = {
    "31337": {
      "0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2": "weth",
      "0x68b3465833fb72a70ecdf485e0e4c7bd8665fc45": "uniswap_v3_router",
      "0x7a250d5630b4cf539739df2c5dacb4c659f2488d": "uniswap_v2_router",
      "0x87870bca3f3fd6335c3f4ce8392d69350b4fa4e2": "aave_pool",
      "0xae7ab96520de3a18e5e111b5eaab095312d7fe84": "steth",
      "0x7f39c581f595b53c5cb19bd0b3f8da6c935e2ca0": "wsteth",
      "0xce15294273cfb9d9b628f4d61636623decdf4fdc": "rocket_deposit_pool"
    },
    "11155111": {
      "0xfff9976782d46cc05630d1f6ebab18b2324d6b14": "weth",
      "0x3bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e": "uniswap_v3_router",
      "0xee567fe1712faf6149d80da1e6934e354124cfe3": "uniswap_v2_router",
      "0x3c2e94e027194142b47d6a28c644bdfb670133ea": "lighter_messaging",
      "0x4e59b44847b379578588920ca78fbf26c0b4956c": "flash_create2_deployer",
      "0xfd0bf71f60660e2f608ed56e1659c450eb113120": "canonical_bridge",
      "0xfbb0621e0b23b5478b630bd55a5f21f67730b0f1": "canonical_bridge",
      "0xaae29b0366299461418f5324a79afc425be5ae21": "arbitrum_inbox",
      "0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa": "cctp_messenger",
      "0x1238536071e1c677a632429e3655c799b22cda52": "uniswap_v3_positions"
    }
  };
  var ADDRESS_FIELDS = [
    "target",
    "token",
    "tokenIn",
    "tokenOut",
    "spender",
    "recipient",
    "onBehalfOf"
  ];
  var INTEGER_FIELDS = [
    "amount",
    "amountIn",
    "amountOut",
    "minOut",
    "maxIn",
    "fee",
    "deadline",
    // Lighter (DA-96): side is 0 buy or 1 sell, orderType 0 limit or 1 market.
    "account",
    "market",
    "base",
    "price",
    "side",
    "orderType",
    "asset",
    "route",
    // Flash arbitrage (DA-107): source is 0 Balancer or 1 Uniswap.
    "source",
    "loanFee",
    "buyFee",
    "sellFee",
    "minMid",
    "minProfit",
    // CCTP (DA-110): the destination domain, the most Circle keeps, and the finality.
    "domain",
    "maxFee",
    "finality",
    // V3 liquidity (DA-113): ticks are signed.
    "tokenId",
    "liquidity",
    "amount0",
    "amount1",
    "min0",
    "min1",
    "lower",
    "upper"
  ];
  var PROCEEDS_FIELDS = ["recipient", "onBehalfOf"];
  var SELECTOR_APPROVE = "0x095ea7b3";
  var SELECTOR_DEPOSIT = "0xd0e30db0";
  var SELECTOR_WETH_WITHDRAW = "0x2e1a7d4d";
  var SELECTOR_MULTICALL = "0x5ae401dc";
  var SELECTOR_EXACT_INPUT_SINGLE = "0x04e45aaf";
  var SELECTOR_EXACT_OUTPUT_SINGLE = "0x5023b4df";
  var SELECTOR_V2_ETH_FOR_TOKENS = "0x7ff36ab5";
  var SELECTOR_V2_TOKENS_FOR_ETH = "0x18cbafe5";
  var SELECTOR_AAVE_SUPPLY = "0x617ba037";
  var SELECTOR_AAVE_WITHDRAW = "0x69328dec";
  var SELECTOR_AAVE_BORROW = "0xa415bcad";
  var SELECTOR_AAVE_REPAY = "0x573ade81";
  var SELECTOR_LIDO_SUBMIT = "0xa1903eab";
  var SELECTOR_WSTETH_WRAP = "0xea598cb0";
  var SELECTOR_WSTETH_UNWRAP = "0xde0e9a3e";
  var SELECTOR_LIGHTER_CREATE_ORDER = "0x3873d062";
  var SELECTOR_LIGHTER_CANCEL_ALL = "0xa4b6f756";
  var SELECTOR_LIGHTER_WITHDRAW = "0xd20191bd";
  var SELECTOR_FLASH_RUN = "0x0ba90a59";
  var FLASH_INIT_HEX_LENGTH = 13368;
  var FLASH_FEES = [100n, 500n, 3000n, 10000n];
  var SELECTOR_OP_DEPOSIT_ETH = "0x9a2ac6d5";
  var SELECTOR_ARBITRUM_RETRYABLE = "0x6e6e8a6a";
  var SELECTOR_CCTP_BURN_WITH_HOOK = "0x779b432d";
  var CCTP_USDC = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
  var CCTP_HOOK_WORD = "636374702d666f7277617264" + "0".repeat(40);
  var CCTP_DOMAINS = { "2": "OP Sepolia", "3": "Arbitrum Sepolia", "6": "Base Sepolia" };
  var SELECTOR_V3_MINT = "0x88316456";
  var SELECTOR_V3_INCREASE = "0x219f5d17";
  var SELECTOR_V3_DECREASE = "0x0c49ccbe";
  var SELECTOR_V3_COLLECT = "0xfc6f7865";
  var SELECTOR_V3_BURN = "0x42966c68";
  var SELECTOR_V3_MULTICALL = "0xac9650d8";
  var V3_TOKEN0 = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
  var V3_TOKEN1 = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
  var V3_SPACING = { "100": 1n, "500": 10n, "3000": 60n, "10000": 200n };
  var V3_MAX_TICK = 887272n;
  var MAX_UINT128 = (1n << 128n) - 1n;
  var OP_DEPOSIT_GAS = 200000n;
  var RETRYABLE_GAS = 100000n;
  var MAX_RETRYABLE_GAS_PRICE = 1000000000n;
  var WORD_HEX = 64;
  var MAX_WORD = "f".repeat(WORD_HEX);
  var ADDRESS_PADDING = "0".repeat(24);
  var APPROVAL_PADDING = "0".repeat(32);
  var ZERO_ADDRESS = "0x" + "0".repeat(40);
  var MAX_UINT256 = (1n << 256n) - 1n;
  var AAVE_VARIABLE_RATE = 2n;
  var ETHER_DECIMALS = 18;
  var MAX_TOKEN_DECIMALS = 77;
  var MIN_GAS = 21000n;
  var MAX_GAS = 1n << 24n;
  var MIN_BATCH_CALLS = 2;
  var MAX_BATCH_CALLS = 10;
  var ROUTER02_HEADS = 5;
  var ROUTER02_INNER_WORDS = 7;
  var ROUTER02_INNER_BYTES = 4 + ROUTER02_INNER_WORDS * 32;
  var ROUTER02_PADDED_HEX = Math.ceil(ROUTER02_INNER_BYTES / 32) * WORD_HEX;
  var MAX_CALENDAR_SECONDS = 253402300799n;
  function addressOf(raw) {
    if (typeof raw !== "string" || !/^0x[0-9a-fA-F]{40}$/.test(raw)) {
      return null;
    }
    const lower = raw.toLowerCase();
    return lower === ZERO_ADDRESS ? null : lower;
  }
  function quantityOf(raw) {
    if (typeof raw !== "string" || !/^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw)) {
      return null;
    }
    return BigInt(raw);
  }
  function decimalOf(raw) {
    if (typeof raw !== "string" || !/^(?:0|[1-9][0-9]{0,77})$/.test(raw)) {
      return null;
    }
    const value = BigInt(raw);
    return value <= MAX_UINT256 ? value : null;
  }
  function splitWords(args, count3) {
    if (args.length !== count3 * WORD_HEX) {
      return null;
    }
    const words = [];
    for (let i = 0; i < count3; i++) {
      words.push(args.slice(i * WORD_HEX, (i + 1) * WORD_HEX));
    }
    return words;
  }
  function addressWord(word) {
    if (word === void 0 || word.slice(0, 24) !== ADDRESS_PADDING) {
      return null;
    }
    return addressOf("0x" + word.slice(24));
  }
  function allowanceWord(word) {
    if (word === void 0 || word === MAX_WORD) {
      return null;
    }
    return BigInt("0x" + word);
  }
  function approvalWord(word) {
    return word === void 0 || word.slice(0, 32) !== APPROVAL_PADDING ? null : allowanceWord(word);
  }
  function amountWord(word) {
    const value = allowanceWord(word);
    return value === null || value === 0n ? null : value;
  }
  function narrowWord(word, bits) {
    const value = amountWord(word);
    return value === null || value >= 1n << BigInt(bits) ? null : value;
  }
  function narrowOrZeroWord(word, bits) {
    const value = allowanceWord(word);
    return value === null || value >= 1n << BigInt(bits) ? null : value;
  }
  function bitWord(word) {
    const value = narrowOrZeroWord(word, 8);
    return value === null || value > 1n ? null : value;
  }
  function wordEquals(word, want) {
    return word !== void 0 && BigInt("0x" + word) === want;
  }
  function assemble(kind, values, max = false) {
    const out = { kind, max };
    for (const name of ADDRESS_FIELDS) {
      const value = values[name];
      if (value === null) {
        return null;
      }
      if (value !== void 0) {
        out[name] = value;
      }
    }
    for (const name of INTEGER_FIELDS) {
      const value = values[name];
      if (value === null) {
        return null;
      }
      if (value !== void 0) {
        out[name] = value;
      }
    }
    return out;
  }
  function payable(kind, value, args) {
    return args === "" && value > 0n ? assemble(kind, { amount: value }) : null;
  }
  function decodeApprove(token, args) {
    const w = splitWords(args, 2);
    if (!w) {
      return null;
    }
    return assemble("erc20_approve", { token, spender: addressWord(w[0]), amount: approvalWord(w[1]) });
  }
  function decodeWethWithdraw(args) {
    const w = splitWords(args, 1);
    if (!w) {
      return null;
    }
    return assemble("weth_withdraw", { amount: amountWord(w[0]) });
  }
  function decodeWstETHUnwrap(args) {
    const w = splitWords(args, 1);
    if (!w) {
      return null;
    }
    return assemble("wsteth_unwrap", { amount: amountWord(w[0]) });
  }
  function finishSwap(kind, values, from) {
    const call = assemble(kind, values);
    if (call === null || call.tokenIn === call.tokenOut || call.recipient !== from) {
      return null;
    }
    return call;
  }
  function decodeRouter02(args, from) {
    if (args.length !== ROUTER02_HEADS * WORD_HEX + ROUTER02_PADDED_HEX) {
      return null;
    }
    const heads = splitWords(args.slice(0, ROUTER02_HEADS * WORD_HEX), ROUTER02_HEADS);
    if (!heads || !wordEquals(heads[1], 0x40n) || !wordEquals(heads[2], 1n) || !wordEquals(heads[3], 0x20n) || !wordEquals(heads[4], BigInt(ROUTER02_INNER_BYTES))) {
      return null;
    }
    const inner = args.slice(ROUTER02_HEADS * WORD_HEX, ROUTER02_HEADS * WORD_HEX + ROUTER02_INNER_BYTES * 2);
    const padding = args.slice(ROUTER02_HEADS * WORD_HEX + ROUTER02_INNER_BYTES * 2);
    if (!/^0*$/.test(padding)) {
      return null;
    }
    const selector = "0x" + inner.slice(0, 8);
    const kind = selector === SELECTOR_EXACT_INPUT_SINGLE ? "uniswap_v3_exact_in" : selector === SELECTOR_EXACT_OUTPUT_SINGLE ? "uniswap_v3_exact_out" : null;
    const w = splitWords(inner.slice(8), ROUTER02_INNER_WORDS);
    if (kind === null || !w || !wordEquals(w[6], 0n)) {
      return null;
    }
    const amounts = kind === "uniswap_v3_exact_in" ? { amountIn: amountWord(w[4]), minOut: amountWord(w[5]) } : { amountOut: amountWord(w[4]), maxIn: amountWord(w[5]) };
    return finishSwap(
      kind,
      {
        tokenIn: addressWord(w[0]),
        tokenOut: addressWord(w[1]),
        fee: narrowWord(w[2], 24),
        recipient: addressWord(w[3]),
        deadline: narrowWord(heads[0], 64),
        ...amounts
      },
      from
    );
  }
  function isWETH(address, tables) {
    return address !== null && tables.roles.get(address) === "weth";
  }
  function decodeV2ETHForTokens(args, value, from, tables) {
    const w = splitWords(args, 7);
    if (!w || value === 0n || !wordEquals(w[1], 4n * 32n) || !wordEquals(w[4], 2n)) {
      return null;
    }
    const tokenIn = addressWord(w[5]);
    if (!isWETH(tokenIn, tables)) {
      return null;
    }
    return finishSwap(
      "uniswap_v2_eth_for_tokens",
      {
        amountIn: value,
        minOut: amountWord(w[0]),
        recipient: addressWord(w[2]),
        deadline: narrowWord(w[3], 64),
        tokenIn,
        tokenOut: addressWord(w[6])
      },
      from
    );
  }
  function decodeV2TokensForETH(args, from, tables) {
    const w = splitWords(args, 8);
    if (!w || !wordEquals(w[2], 5n * 32n) || !wordEquals(w[5], 2n)) {
      return null;
    }
    const tokenOut = addressWord(w[7]);
    if (!isWETH(tokenOut, tables)) {
      return null;
    }
    return finishSwap(
      "uniswap_v2_tokens_for_eth",
      {
        amountIn: amountWord(w[0]),
        minOut: amountWord(w[1]),
        recipient: addressWord(w[3]),
        deadline: narrowWord(w[4], 64),
        tokenIn: addressWord(w[6]),
        tokenOut
      },
      from
    );
  }
  function decodeAaveSupply(args) {
    const w = splitWords(args, 4);
    if (!w || !wordEquals(w[3], 0n)) {
      return null;
    }
    return assemble("aave_supply", {
      token: addressWord(w[0]),
      amount: amountWord(w[1]),
      onBehalfOf: addressWord(w[2])
    });
  }
  function decodeAaveWithdraw(args) {
    const w = splitWords(args, 3);
    if (!w) {
      return null;
    }
    const max = w[1] === MAX_WORD;
    return assemble(
      "aave_withdraw",
      { token: addressWord(w[0]), amount: max ? void 0 : amountWord(w[1]), recipient: addressWord(w[2]) },
      max
    );
  }
  function decodeAaveBorrow(args) {
    const w = splitWords(args, 5);
    if (!w || !wordEquals(w[2], AAVE_VARIABLE_RATE) || !wordEquals(w[3], 0n)) {
      return null;
    }
    return assemble("aave_borrow", {
      token: addressWord(w[0]),
      amount: amountWord(w[1]),
      onBehalfOf: addressWord(w[4])
    });
  }
  function decodeAaveRepay(args) {
    const w = splitWords(args, 4);
    if (!w || !wordEquals(w[2], AAVE_VARIABLE_RATE)) {
      return null;
    }
    const max = w[1] === MAX_WORD;
    return assemble(
      "aave_repay",
      { token: addressWord(w[0]), amount: max ? void 0 : amountWord(w[1]), onBehalfOf: addressWord(w[3]) },
      max
    );
  }
  function decodeLidoSubmit(args, value) {
    const w = splitWords(args, 1);
    if (!w || value === 0n || !wordEquals(w[0], 0n)) {
      return null;
    }
    return assemble("lido_submit", { amount: value });
  }
  function decodeWstETHWrap(args, tables) {
    const w = splitWords(args, 1);
    const steth = [...tables.roles].filter(([, role]) => role === "steth").map(([address]) => address);
    if (!w || steth.length !== 1) {
      return null;
    }
    return assemble("wsteth_wrap", { token: steth[0], amount: amountWord(w[0]) });
  }
  function decodeLighter(selector, args) {
    if (selector === SELECTOR_LIGHTER_CREATE_ORDER) {
      const w = splitWords(args, 6);
      return w ? assemble("lighter_create_order", {
        account: narrowOrZeroWord(w[0], 48),
        market: narrowOrZeroWord(w[1], 64),
        base: narrowWord(w[2], 48),
        price: narrowWord(w[3], 32),
        side: bitWord(w[4]),
        orderType: bitWord(w[5])
      }) : null;
    }
    if (selector === SELECTOR_LIGHTER_CANCEL_ALL) {
      const w = splitWords(args, 1);
      return w ? assemble("lighter_cancel_all_orders", { account: narrowOrZeroWord(w[0], 48) }) : null;
    }
    if (selector === SELECTOR_LIGHTER_WITHDRAW) {
      const w = splitWords(args, 4);
      return w ? assemble("lighter_withdraw", {
        account: narrowOrZeroWord(w[0], 48),
        asset: narrowWord(w[1], 16),
        route: bitWord(w[2]),
        base: narrowWord(w[3], 64)
      }) : null;
    }
    return void 0;
  }
  function decodeFlashDeploy(hex, value) {
    if (value !== 0n || hex.length !== 2 * WORD_HEX + FLASH_INIT_HEX_LENGTH || hex.slice(0, WORD_HEX) !== hex.slice(-WORD_HEX)) {
      return null;
    }
    return assemble("flash_deploy_receiver", { recipient: addressWord(hex.slice(0, WORD_HEX)) });
  }
  function decodeFlashRun(args, from) {
    const w = splitWords(args, 9);
    if (!w) {
      return null;
    }
    const source = bitWord(w[0]);
    const loanFee = narrowOrZeroWord(w[1], 24);
    const buyFee = narrowWord(w[4], 24);
    const sellFee = narrowWord(w[5], 24);
    if (source === null || loanFee === null || buyFee === null || sellFee === null) {
      return null;
    }
    const pool = (f) => FLASH_FEES.includes(f);
    const loanOk = source === 1n && pool(loanFee) && loanFee !== buyFee && loanFee !== sellFee;
    if (!pool(buyFee) || !pool(sellFee) || buyFee === sellFee || !loanOk) {
      return null;
    }
    return assemble("flash_arbitrage", {
      recipient: from,
      token: addressWord(w[2]),
      amount: amountWord(w[3]),
      source,
      loanFee: source === 1n ? loanFee : void 0,
      buyFee,
      sellFee,
      minMid: amountWord(w[6]),
      minProfit: amountWord(w[7]),
      deadline: narrowWord(w[8], 64)
    });
  }
  function decodeOPDeposit(args, value) {
    const w = splitWords(args, 4);
    if (!w || value === 0n || !wordEquals(w[1], OP_DEPOSIT_GAS) || !wordEquals(w[2], 96n) || !wordEquals(w[3], 0n)) {
      return null;
    }
    return assemble("op_deposit_eth", { amount: value, recipient: addressWord(w[0]) });
  }
  function decodeRetryable(args, value) {
    const w = splitWords(args, 9);
    if (!w) {
      return null;
    }
    const to = addressWord(w[0]);
    const amount = amountWord(w[1]);
    const submission = amountWord(w[2]);
    const price = amountWord(w[6]);
    if (to === null || addressWord(w[3]) !== to || addressWord(w[4]) !== to || amount === null || submission === null || price === null || price > MAX_RETRYABLE_GAS_PRICE || !wordEquals(w[5], RETRYABLE_GAS) || !wordEquals(w[7], 256n) || !wordEquals(w[8], 0n) || value !== amount + submission + RETRYABLE_GAS * price) {
      return null;
    }
    return assemble("arbitrum_retryable", { amount, recipient: to });
  }
  function decodeCCTPBurn(args) {
    const w = splitWords(args, 10);
    if (!w) {
      return null;
    }
    const amount = amountWord(w[0]);
    const domain = narrowWord(w[1], 32);
    const maxFee = allowanceWord(w[5]);
    const finality = narrowWord(w[6], 32);
    if (amount === null || domain === null || CCTP_DOMAINS[domain.toString()] === void 0 || addressWord(w[3]) !== CCTP_USDC || !wordEquals(w[4], 0n) || maxFee === null || maxFee >= amount || finality !== 1000n && finality !== 2000n || !wordEquals(w[7], 256n) || !wordEquals(w[8], 32n) || w[9] !== CCTP_HOOK_WORD) {
      return null;
    }
    return assemble("cctp_burn_with_hook", { amount, domain, maxFee, finality, token: CCTP_USDC, recipient: addressWord(w[2]) });
  }
  function tickWord(word) {
    if (word === void 0) {
      return null;
    }
    let value = BigInt("0x" + word);
    if (value >= 1n << 255n) {
      value -= 1n << 256n;
    }
    return value >= -V3_MAX_TICK && value <= V3_MAX_TICK ? value : null;
  }
  function depositHolds(a0, a1, m0, m1) {
    return a0 !== null && a1 !== null && m0 !== null && m1 !== null && (a0 > 0n || a1 > 0n) && (m0 > 0n || m1 > 0n) && m0 <= a0 && m1 <= a1;
  }
  function nonZero(v) {
    return v === 0n ? void 0 : v;
  }
  function decodeV3Mint(args) {
    const w = splitWords(args, 11);
    if (!w) {
      return null;
    }
    const fee = narrowWord(w[2], 24);
    const spacing = fee === null ? void 0 : V3_SPACING[fee.toString()];
    const lower = tickWord(w[3]);
    const upper = tickWord(w[4]);
    const [a0, a1, m0, m1] = [allowanceWord(w[5]), allowanceWord(w[6]), allowanceWord(w[7]), allowanceWord(w[8])];
    if (addressWord(w[0]) !== V3_TOKEN0 || addressWord(w[1]) !== V3_TOKEN1 || spacing === void 0 || lower === null || upper === null || lower >= upper || lower % spacing !== 0n || upper % spacing !== 0n || !depositHolds(a0, a1, m0, m1)) {
      return null;
    }
    return assemble("v3_mint", {
      tokenIn: V3_TOKEN0,
      tokenOut: V3_TOKEN1,
      fee,
      lower,
      upper,
      recipient: addressWord(w[9]),
      deadline: narrowWord(w[10], 64),
      amount0: nonZero(a0),
      amount1: nonZero(a1),
      min0: nonZero(m0),
      min1: nonZero(m1)
    });
  }
  function decodeV3Increase(args) {
    const w = splitWords(args, 6);
    if (!w) {
      return null;
    }
    const [a0, a1, m0, m1] = [allowanceWord(w[1]), allowanceWord(w[2]), allowanceWord(w[3]), allowanceWord(w[4])];
    if (!depositHolds(a0, a1, m0, m1)) {
      return null;
    }
    return assemble("v3_increase", {
      tokenId: amountWord(w[0]),
      deadline: narrowWord(w[5], 64),
      amount0: nonZero(a0),
      amount1: nonZero(a1),
      min0: nonZero(m0),
      min1: nonZero(m1)
    });
  }
  function decodeV3Collect(args) {
    const w = splitWords(args, 4);
    if (!w || !wordEquals(w[2], MAX_UINT128) || !wordEquals(w[3], MAX_UINT128)) {
      return null;
    }
    return assemble("v3_collect", { tokenId: amountWord(w[0]), recipient: addressWord(w[1]) });
  }
  function decodeV3DecreaseCollect(args) {
    const w = splitWords(args, 17);
    if (!w || !wordEquals(w[0], 32n) || !wordEquals(w[1], 2n) || !wordEquals(w[2], 64n) || !wordEquals(w[3], 288n) || !wordEquals(w[4], 164n) || !wordEquals(w[11], 132n)) {
      return null;
    }
    const dec = args.slice(5 * WORD_HEX, 5 * WORD_HEX + 328);
    const col = args.slice(12 * WORD_HEX, 12 * WORD_HEX + 264);
    if (args.slice(5 * WORD_HEX + 328, 11 * WORD_HEX) !== "0".repeat(56) || args.slice(12 * WORD_HEX + 264) !== "0".repeat(56) || "0x" + dec.slice(0, 8) !== SELECTOR_V3_DECREASE || "0x" + col.slice(0, 8) !== SELECTOR_V3_COLLECT) {
      return null;
    }
    const d = splitWords(dec.slice(8), 5);
    const collect = decodeV3Collect(col.slice(8));
    if (!d || collect === null) {
      return null;
    }
    const tokenId = amountWord(d[0]);
    const liquidity = amountWord(d[1]);
    const m0 = allowanceWord(d[2]);
    const m1 = allowanceWord(d[3]);
    if (tokenId === null || tokenId !== collect.tokenId || liquidity === null || liquidity > MAX_UINT128 || m0 === null || m1 === null || m0 === 0n && m1 === 0n) {
      return null;
    }
    return assemble("v3_decrease_collect", {
      tokenId,
      liquidity,
      min0: nonZero(m0),
      min1: nonZero(m1),
      deadline: narrowWord(d[4], 64),
      recipient: collect.recipient ?? null
    });
  }
  function decodeV3(selector, args) {
    switch (selector) {
      case SELECTOR_V3_MINT:
        return decodeV3Mint(args);
      case SELECTOR_V3_INCREASE:
        return decodeV3Increase(args);
      case SELECTOR_V3_MULTICALL:
        return decodeV3DecreaseCollect(args);
      case SELECTOR_V3_COLLECT:
        return decodeV3Collect(args);
      case SELECTOR_V3_BURN: {
        const w = splitWords(args, 1);
        return w ? assemble("v3_burn", { tokenId: amountWord(w[0]) }) : null;
      }
      default:
        return void 0;
    }
  }
  function decodeByRole(role, selector, args, value, from, tables) {
    switch (role) {
      case "weth":
        if (selector === SELECTOR_DEPOSIT) return payable("weth_deposit", value, args);
        if (selector === SELECTOR_WETH_WITHDRAW) return value === 0n ? decodeWethWithdraw(args) : null;
        return void 0;
      case "aave_pool":
        if (value !== 0n) return null;
        if (selector === SELECTOR_AAVE_SUPPLY) return decodeAaveSupply(args);
        if (selector === SELECTOR_AAVE_WITHDRAW) return decodeAaveWithdraw(args);
        if (selector === SELECTOR_AAVE_BORROW) return decodeAaveBorrow(args);
        if (selector === SELECTOR_AAVE_REPAY) return decodeAaveRepay(args);
        return void 0;
      case "uniswap_v3_router":
        if (selector === SELECTOR_MULTICALL) return value === 0n ? decodeRouter02(args, from) : null;
        return void 0;
      case "uniswap_v2_router":
        if (selector === SELECTOR_V2_ETH_FOR_TOKENS) return decodeV2ETHForTokens(args, value, from, tables);
        if (selector === SELECTOR_V2_TOKENS_FOR_ETH) return value === 0n ? decodeV2TokensForETH(args, from, tables) : null;
        return void 0;
      case "steth":
        if (selector === SELECTOR_LIDO_SUBMIT) return decodeLidoSubmit(args, value);
        return void 0;
      case "wsteth":
        if (selector === SELECTOR_WSTETH_WRAP) return value === 0n ? decodeWstETHWrap(args, tables) : null;
        if (selector === SELECTOR_WSTETH_UNWRAP) return value === 0n ? decodeWstETHUnwrap(args) : null;
        return void 0;
      case "rocket_deposit_pool":
        if (selector === SELECTOR_DEPOSIT) return payable("rocketpool_deposit", value, args);
        return void 0;
      case "lighter_messaging":
        return value === 0n ? decodeLighter(selector, args) : null;
      case "flash_receiver":
        return selector === SELECTOR_FLASH_RUN && value === 0n ? decodeFlashRun(args, from) : null;
      case "canonical_bridge":
        return selector === SELECTOR_OP_DEPOSIT_ETH ? decodeOPDeposit(args, value) : void 0;
      case "arbitrum_inbox":
        return selector === SELECTOR_ARBITRUM_RETRYABLE ? decodeRetryable(args, value) : void 0;
      case "cctp_messenger":
        if (selector === SELECTOR_CCTP_BURN_WITH_HOOK) return value === 0n ? decodeCCTPBurn(args) : null;
        return void 0;
      case "uniswap_v3_positions": {
        const call = decodeV3(selector, args);
        return call === void 0 || value === 0n ? call : null;
      }
      default:
        return void 0;
    }
  }
  function decodeCall(toRaw, valueHex, dataHex, from, tables) {
    const to = addressOf(toRaw);
    const value = quantityOf(valueHex);
    if (to === null || value === null || typeof dataHex !== "string" || !/^0x(?:[0-9a-fA-F]{2})*$/.test(dataHex)) {
      return null;
    }
    const role = tables.roles.get(to);
    if (dataHex === "0x") {
      const call = role === "wsteth" ? payable("lido_stake_wrap", value, "") : null;
      return call === null ? null : { ...call, target: to };
    }
    if (dataHex.length < 10) {
      return null;
    }
    const data = dataHex.toLowerCase();
    if (role === "flash_create2_deployer") {
      const call = decodeFlashDeploy(data.slice(2), value);
      return call === null ? null : { ...call, target: to };
    }
    const selector = data.slice(0, 10);
    const args = data.slice(10);
    let fields = decodeByRole(role, selector, args, value, from, tables);
    if (fields === void 0) {
      fields = tables.tokens.has(to) && selector === SELECTOR_APPROVE && value === 0n ? decodeApprove(to, args) : null;
    }
    return fields === null ? null : { ...fields, target: to };
  }
  function present(raw, parse) {
    return raw === void 0 ? void 0 : parse(raw);
  }
  function tokenAddressOf(raw) {
    return raw !== null && typeof raw === "object" ? addressOf(raw.address) : null;
  }
  function choiceOf(zero, one) {
    return (raw) => raw === zero ? 0n : raw === one ? 1n : null;
  }
  function lighterOf(raw) {
    return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? raw : null;
  }
  function flashOf(raw) {
    return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? raw : null;
  }
  function cctpOf(raw) {
    return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? raw : null;
  }
  function positionOf(raw) {
    return raw !== null && typeof raw === "object" && !Array.isArray(raw) ? raw : null;
  }
  function tickOf(raw) {
    if (typeof raw !== "string" || !/^(?:0|-?[1-9][0-9]{0,6})$/.test(raw)) {
      return null;
    }
    const value = BigInt(raw);
    return value >= -V3_MAX_TICK && value <= V3_MAX_TICK ? value : null;
  }
  function feeOf(raw) {
    return typeof raw === "number" && Number.isSafeInteger(raw) && raw >= 0 ? BigInt(raw) : null;
  }
  function viewFields(view) {
    const kind = CALL_KINDS.find((k) => k === view.kind);
    if (kind === void 0 || view.max !== void 0 && typeof view.max !== "boolean") {
      return null;
    }
    const lighter = view.lighter === void 0 ? {} : lighterOf(view.lighter);
    const flash = view.flash === void 0 ? {} : flashOf(view.flash);
    const cctp = view.cctp === void 0 ? {} : cctpOf(view.cctp);
    const position = view.position === void 0 ? {} : positionOf(view.position);
    if (lighter === null || flash === null || cctp === null || position === null) {
      return null;
    }
    return assemble(
      kind,
      {
        target: addressOf(view.target),
        token: present(view.token, tokenAddressOf),
        tokenIn: present(view.tokenIn, tokenAddressOf),
        tokenOut: present(view.tokenOut, tokenAddressOf),
        spender: present(view.spender, addressOf),
        recipient: present(view.recipient, addressOf),
        onBehalfOf: present(view.onBehalfOf, addressOf),
        amount: present(view.amount, decimalOf),
        amountIn: present(view.amountIn, decimalOf),
        amountOut: present(view.amountOut, decimalOf),
        minOut: present(view.minOut, decimalOf),
        maxIn: present(view.maxIn, decimalOf),
        fee: present(view.fee, feeOf),
        deadline: present(view.deadline, decimalOf),
        account: present(lighter.account, decimalOf),
        market: present(lighter.market, decimalOf),
        base: present(lighter.base, decimalOf),
        price: present(lighter.price, decimalOf),
        side: present(lighter.side, choiceOf("buy", "sell")),
        orderType: present(lighter.orderType, choiceOf("limit", "market")),
        asset: present(lighter.asset, decimalOf),
        route: present(lighter.route, decimalOf),
        source: present(flash.source, choiceOf("balancer", "uniswap")),
        loanFee: present(flash.loanFee, decimalOf),
        buyFee: present(flash.buyFee, decimalOf),
        sellFee: present(flash.sellFee, decimalOf),
        minMid: present(flash.minMid, decimalOf),
        minProfit: present(flash.minProfit, decimalOf),
        domain: present(cctp.domain, decimalOf),
        maxFee: present(cctp.maxFee, decimalOf),
        finality: present(cctp.finality, decimalOf),
        tokenId: present(position.tokenId, decimalOf),
        liquidity: present(position.liquidity, decimalOf),
        amount0: present(position.amount0, decimalOf),
        amount1: present(position.amount1, decimalOf),
        min0: present(position.min0, decimalOf),
        min1: present(position.min1, decimalOf),
        lower: present(position.lower, tickOf),
        upper: present(position.upper, tickOf)
      },
      view.max === true
    );
  }
  function sameFields(a, b) {
    return a.kind === b.kind && a.max === b.max && ADDRESS_FIELDS.every((name) => a[name] === b[name]) && INTEGER_FIELDS.every((name) => a[name] === b[name]);
  }
  function ownsProceeds(call, account) {
    return PROCEEDS_FIELDS.every((name) => call[name] === void 0 || call[name] === account);
  }
  function parseTables(rolesRaw, tokensRaw) {
    if (rolesRaw === null || typeof rolesRaw !== "object" || tokensRaw === null || typeof tokensRaw !== "object") {
      return null;
    }
    const roles = /* @__PURE__ */ new Map();
    for (const [key, value] of Object.entries(rolesRaw)) {
      const address = addressOf(key);
      const role = ROLES.find((r) => r === value);
      if (address === null || role === void 0 || roles.has(address)) {
        return null;
      }
      roles.set(address, role);
    }
    const tokens = /* @__PURE__ */ new Map();
    for (const [key, value] of Object.entries(tokensRaw)) {
      const address = addressOf(key);
      if (address === null || tokens.has(address) || typeof value !== "number" || !Number.isInteger(value) || value < 0 || value > MAX_TOKEN_DECIMALS) {
        return null;
      }
      tokens.set(address, value);
    }
    return { roles, tokens };
  }
  function rolesPinned(roles, chainId) {
    const pinned = PINNED_ROLES[String(chainId)];
    if (pinned === void 0) {
      return false;
    }
    let receivers = 0;
    for (const [address, role] of roles) {
      if (role === "flash_receiver" && pinned[address] === void 0 && Object.values(pinned).includes("flash_create2_deployer")) {
        receivers++;
        continue;
      }
      if (pinned[address] !== role) {
        return false;
      }
    }
    return receivers <= 1;
  }
  function tokenWant(call, view, tables) {
    const want = /* @__PURE__ */ new Map();
    for (const name of ["token", "tokenIn", "tokenOut"]) {
      const address = call[name];
      const shown = view[name];
      if (address !== void 0 && shown !== void 0) {
        want.set(address, shown.decimals);
      }
    }
    const role = call.target === void 0 ? void 0 : tables.roles.get(call.target);
    if (call.target !== void 0 && role !== void 0 && ROLE_TOKENS[role] !== void 0 && !want.has(call.target)) {
      want.set(call.target, ETHER_DECIMALS);
    }
    return want;
  }
  function tokenTableAgrees(want, tables) {
    if (want.size !== tables.tokens.size) {
      return false;
    }
    for (const [address, decimals] of want) {
      if (tables.tokens.get(address) !== decimals) {
        return false;
      }
    }
    return true;
  }
  var SYMBOL_FORM = /^[A-Za-z0-9]{1,16}$/;
  var VENUE_FORM = /^[A-Za-z0-9.-](?:[A-Za-z0-9 .-]{0,22}[A-Za-z0-9.-])?$/;
  function formatUnits(value, decimals) {
    const base = 10n ** BigInt(decimals);
    const fraction = (value % base).toString().padStart(decimals, "0").replace(/0+$/, "");
    const whole = (value / base).toString();
    return fraction === "" ? whole : `${whole}.${fraction}`;
  }
  function symbolOf(token) {
    if (token === null || typeof token !== "object") {
      return null;
    }
    const symbol = token.symbol;
    return typeof symbol === "string" && SYMBOL_FORM.test(symbol) && symbol.toUpperCase() !== "ETH" ? symbol : null;
  }
  function venueOf(call, view) {
    const contract = call.kind === "erc20_approve" ? call.spender : call.target;
    if (call.kind === "erc20_approve" && call.amount === 0n && view.venue === void 0 && view.venueContract === void 0) {
      return "";
    }
    const named = addressOf(view.venueContract);
    const venue = view.venue;
    if (named === null || named !== contract || typeof venue !== "string" || !VENUE_FORM.test(venue)) {
      return null;
    }
    return venue;
  }
  function tokenAmount(value, token) {
    const symbol = symbolOf(token);
    if (value === void 0 || symbol === null || token === void 0) {
      return null;
    }
    const decimals = token.decimals;
    if (!Number.isInteger(decimals) || decimals < 0 || decimals > MAX_TOKEN_DECIMALS) {
      return null;
    }
    return `${formatUnits(value, decimals)} ${symbol}`;
  }
  function ether(value) {
    return value === void 0 ? null : formatUnits(value, ETHER_DECIMALS);
  }
  function tokenEntries(call, view) {
    const shown = [];
    for (const name of ["token", "tokenIn", "tokenOut"]) {
      if (call[name] === void 0) {
        continue;
      }
      const token = view[name];
      const symbol = symbolOf(token);
      if (symbol === null || token === void 0) {
        return null;
      }
      shown.push(`${symbol} ${token.address}`);
    }
    return shown;
  }
  function tokenLine(entries) {
    if (entries.length === 0) {
      return "";
    }
    return `${entries.length === 1 ? "Token" : "Tokens"}: ${entries.join(", ")}`;
  }
  function utcTime(unixSeconds) {
    return new Date(Number(unixSeconds) * 1e3).toISOString().replace("T", " ").replace(".000Z", " UTC");
  }
  function count(n, unit) {
    return `${n.toString()} ${unit}${n === 1n ? "" : "s"}`;
  }
  function expiry(deadline, nowMs) {
    if (deadline > MAX_CALENDAR_SECONDS) {
      return "after the year 9999";
    }
    const at = utcTime(deadline);
    const now = BigInt(Math.floor(nowMs / 1e3));
    if (deadline <= now) {
      return `${at}, which has already passed, so the swap will fail`;
    }
    const left = deadline - now;
    const ahead = left < 60n ? count(left, "second") : left < 3600n ? count(left / 60n, "minute") : left < 86400n ? count(left / 3600n, "hour") : count(left / 86400n, "day");
    return `${at}, in ${ahead}`;
  }
  function sentence(parts, ...values) {
    let out = parts[0] ?? "";
    for (let i = 0; i < values.length; i++) {
      const value = values[i];
      if (value === null || value === void 0) {
        return null;
      }
      out += value + (parts[i + 1] ?? "");
    }
    return out;
  }
  function describeSwap(call, view, nowMs) {
    const venue = venueOf(call, view);
    const fee = call.fee === void 0 ? null : formatUnits(call.fee, 4);
    const expires = call.deadline === void 0 ? null : expiry(call.deadline, nowMs);
    const detail = sentence`Proceeds go to your own account. Expires ${expires}.`;
    switch (call.kind) {
      case "uniswap_v3_exact_in":
        return [
          sentence`Swap exactly ${tokenAmount(call.amountIn, view.tokenIn)} for at least ${tokenAmount(call.minOut, view.tokenOut)} (${venue}, fee ${fee}%)`,
          detail
        ];
      case "uniswap_v3_exact_out":
        return [
          sentence`Swap at most ${tokenAmount(call.maxIn, view.tokenIn)} for exactly ${tokenAmount(call.amountOut, view.tokenOut)} (${venue}, fee ${fee}%)`,
          detail
        ];
      case "uniswap_v2_eth_for_tokens":
        return [sentence`Swap exactly ${ether(call.amountIn)} ETH for at least ${tokenAmount(call.minOut, view.tokenOut)} (${venue})`, detail];
      default:
        return [sentence`Swap exactly ${tokenAmount(call.amountIn, view.tokenIn)} for at least ${ether(call.minOut)} ETH (${venue})`, detail];
    }
  }
  function withoutVenue(view, line) {
    return view.venue === void 0 && view.venueContract === void 0 ? [line, ""] : [null, null];
  }
  function describe(call, view, nowMs) {
    const symbol = symbolOf(view.token);
    const amount = tokenAmount(call.amount, view.token);
    switch (call.kind) {
      case "erc20_approve": {
        const venue = venueOf(call, view);
        const spender = sentence`Spender: ${view.spender ?? null}`;
        if (call.amount !== 0n) {
          return [sentence`Approve ${venue} to spend exactly ${amount}`, spender];
        }
        return [
          venue === "" ? sentence`Revoke the permission of an unlisted spender to spend ${symbol}` : sentence`Revoke ${venue}'s permission to spend ${symbol}`,
          spender
        ];
      }
      case "weth_deposit":
        return withoutVenue(view, sentence`Wrap ${ether(call.amount)} ETH into ${ROLE_TOKENS.weth ?? null}`);
      case "weth_withdraw":
        return withoutVenue(view, sentence`Unwrap ${ether(call.amount)} ${ROLE_TOKENS.weth ?? null} into ETH`);
      case "uniswap_v3_exact_in":
      case "uniswap_v3_exact_out":
      case "uniswap_v2_eth_for_tokens":
      case "uniswap_v2_tokens_for_eth":
        return describeSwap(call, view, nowMs);
      case "aave_supply":
        return [sentence`Supply ${amount} to ${venueOf(call, view)} for your own account`, ""];
      case "aave_withdraw":
        return [
          call.max ? sentence`Withdraw your entire ${symbol} balance from ${venueOf(call, view)} to your own account` : sentence`Withdraw ${amount} from ${venueOf(call, view)} to your own account`,
          ""
        ];
      case "aave_borrow":
        return [sentence`Borrow ${amount} from ${venueOf(call, view)} for your own account (variable rate)`, ""];
      case "aave_repay":
        return [
          call.max ? sentence`Repay your entire ${symbol} debt to ${venueOf(call, view)} for your own account` : sentence`Repay ${amount} to ${venueOf(call, view)} for your own account`,
          ""
        ];
      case "lido_submit":
        return withoutVenue(view, sentence`Stake ${ether(call.amount)} ETH with Lido for ${ROLE_TOKENS.steth ?? null}`);
      case "lido_stake_wrap":
        return withoutVenue(view, sentence`Stake ${ether(call.amount)} ETH with Lido for ${ROLE_TOKENS.wsteth ?? null}`);
      case "wsteth_wrap":
        return withoutVenue(view, sentence`Wrap ${amount} into ${ROLE_TOKENS.wsteth ?? null}`);
      case "wsteth_unwrap":
        return withoutVenue(view, sentence`Unwrap ${ether(call.amount)} ${ROLE_TOKENS.wsteth ?? null} into ${ROLE_TOKENS.steth ?? null}`);
      case "rocketpool_deposit":
        return withoutVenue(view, sentence`Deposit ${ether(call.amount)} ETH into Rocket Pool for rETH`);
      case "lighter_create_order":
      case "lighter_cancel_all_orders":
      case "lighter_withdraw":
        return describeLighter(call, view);
      case "op_deposit_eth":
        return [sentence`Bridge ${ether(call.amount)} ETH through the ${venueOf(call, view)} to your own address`, ""];
      case "arbitrum_retryable":
        return [
          sentence`Bridge ${ether(call.amount)} ETH through the ${venueOf(call, view)} to your own address`,
          "The value sent also pays the Arbitrum submission and L2 gas fees. Unused fees are refunded to your address."
        ];
      case "cctp_burn_with_hook": {
        const destination = call.domain === void 0 ? null : CCTP_DOMAINS[call.domain.toString()] ?? null;
        return [
          sentence`Send ${amount} to ${destination} by ${venueOf(call, view)}`,
          sentence`Circle mints it to your own address and keeps up to ${tokenAmount(call.maxFee, view.token)}.`
        ];
      }
      case "v3_mint":
      case "v3_increase":
      case "v3_decrease_collect":
      case "v3_collect":
      case "v3_burn":
        return describeV3(call, view, nowMs);
      case "flash_deploy_receiver":
        return withoutVenue(view, sentence`Deploy your own flash-loan receiver through the CREATE2 deployer ${call.target ?? null}. Only your account can run it, and it pays only your account`);
      case "flash_arbitrage":
        return describeFlash(call, view, nowMs);
    }
  }
  function describeV3(call, view, nowMs) {
    const venue = venueOf(call, view);
    const id = call.tokenId === void 0 ? null : `#${call.tokenId.toString()}`;
    const n = (v) => v === void 0 ? "0" : v.toString();
    const expires = call.deadline === void 0 ? null : sentence`Expires ${expiry(call.deadline, nowMs)}.`;
    switch (call.kind) {
      case "v3_mint": {
        const fee = call.fee === void 0 ? null : formatUnits(call.fee, 4);
        const a0 = tokenAmount(call.amount0 ?? 0n, view.tokenIn);
        const a1 = tokenAmount(call.amount1 ?? 0n, view.tokenOut);
        const m0 = tokenAmount(call.min0 ?? 0n, view.tokenIn);
        const m1 = tokenAmount(call.min1 ?? 0n, view.tokenOut);
        const ticks = call.lower === void 0 || call.upper === void 0 ? null : `${call.lower.toString()} to ${call.upper.toString()}`;
        return [
          sentence`Open a liquidity position (${venue}, fee ${fee}%, ticks ${ticks}) with at most ${a0} and ${a1}, and at least ${m0} and ${m1}, owned by your own account`,
          expires
        ];
      }
      case "v3_increase":
        return [
          sentence`Add to your position ${id} (${venue}) at most ${n(call.amount0)} and ${n(call.amount1)} base units of its two tokens, and at least ${n(call.min0)} and ${n(call.min1)}`,
          expires
        ];
      case "v3_decrease_collect":
        return [
          sentence`Remove ${n(call.liquidity)} liquidity from your position ${id} (${venue}) for at least ${n(call.min0)} and ${n(call.min1)} base units of its two tokens, and collect them with every owed token to your own account`,
          expires
        ];
      case "v3_collect":
        return [sentence`Collect every owed token of your position ${id} (${venue}) to your own account`, ""];
      default:
        return [sentence`Close your empty position ${id} (${venue})`, ""];
    }
  }
  function describeFlash(call, view, nowMs) {
    if (view.venue !== void 0 || view.venueContract !== void 0) {
      return [null, null];
    }
    const pct = (fee) => fee === void 0 ? null : formatUnits(fee, 4);
    const lender = call.source === 0n ? "the Balancer vault" : sentence`the Uniswap ${pct(call.loanFee)}% pool`;
    const expires = call.deadline === void 0 ? null : expiry(call.deadline, nowMs);
    return [
      sentence`Flash arbitrage on your own receiver: borrow ${tokenAmount(call.amount, view.token)} from ${lender}, buy on the ${pct(call.buyFee)}% pool, sell on the ${pct(call.sellFee)}% pool, and receive at least ${tokenAmount(call.minProfit, view.token)} profit in your own account`,
      sentence`Expires ${expires}.`
    ];
  }
  function describeLighter(call, view) {
    const venue = venueOf(call, view);
    const n = (v) => v === void 0 ? null : v.toString();
    const units = "Sizes and prices are in Lighter's integer units for the market. The app showed them as decimals before it opened this page.";
    switch (call.kind) {
      case "lighter_create_order": {
        const side = call.side === 1n ? "Sell" : "Buy";
        const type = call.orderType === 1n ? "market" : "limit";
        return [
          sentence`${side} ${n(call.base)} size units on market ${n(call.market)} at price ${n(call.price)} (${type} order, ${venue}, your account ${n(call.account)})`,
          units
        ];
      }
      case "lighter_cancel_all_orders":
        return [sentence`Cancel every open order of your account ${n(call.account)} (${venue})`, ""];
      default:
        return [
          sentence`Withdraw ${n(call.base)} units of asset ${n(call.asset)} from your account ${n(call.account)} (${venue}) to your own address`,
          units
        ];
    }
  }
  function checkCall(call, from, tables, nowMs) {
    if (call === null || typeof call !== "object" || call.view === null || typeof call.view !== "object") {
      return { ok: false, errorCode: "invalid_session_payload" };
    }
    const decoded = decodeCall(call.to, call.valueHex, call.dataHex, from, tables);
    if (decoded === null) {
      return { ok: false, errorCode: "calldata_not_canonical" };
    }
    const reviewed = viewFields(call.view);
    if (reviewed === null || !sameFields(decoded, reviewed)) {
      return { ok: false, errorCode: "payload_view_mismatch" };
    }
    if (!ownsProceeds(decoded, from)) {
      return { ok: false, errorCode: "proceeds_not_sender" };
    }
    const [summary, detail] = describe(decoded, call.view, nowMs);
    const entries = tokenEntries(decoded, call.view);
    if (summary === null || detail === null || entries === null) {
      return { ok: false, errorCode: "invalid_call_view" };
    }
    return { ok: true, fields: decoded, want: tokenWant(decoded, call.view, tables), summary, detail, tokenEntries: entries };
  }
  function stepOf(raw) {
    if (raw === void 0) {
      return void 0;
    }
    if (raw === null || typeof raw !== "object") {
      return null;
    }
    const { index, count: count3 } = raw;
    if (typeof index !== "number" || typeof count3 !== "number" || !Number.isInteger(index) || !Number.isInteger(count3) || count3 < MIN_BATCH_CALLS || count3 > MAX_BATCH_CALLS || index < 1 || index > count3) {
      return null;
    }
    return { index, count: count3 };
  }
  function senderOf(raw) {
    return addressOf(raw);
  }
  function prepareSignCall(req, nowMs, chainId) {
    const from = req === null || typeof req !== "object" ? null : addressOf(req.from);
    if (from === null || !Number.isFinite(nowMs)) {
      return { ok: false, errorCode: "invalid_session_payload" };
    }
    const tables = parseTables(req.roles, req.tokens);
    if (tables === null) {
      return { ok: false, errorCode: "invalid_session_payload" };
    }
    if (!rolesPinned(tables.roles, chainId)) {
      return { ok: false, errorCode: "role_not_pinned" };
    }
    const gas = quantityOf(req.gasHex);
    if (gas === null || gas < MIN_GAS || gas > MAX_GAS) {
      return { ok: false, errorCode: "invalid_gas_hint" };
    }
    const step = stepOf(req.step);
    if (step === null) {
      return { ok: false, errorCode: "invalid_session_payload" };
    }
    const checked = checkCall(req, from, tables, nowMs);
    if (!checked.ok) {
      return checked;
    }
    if (!tokenTableAgrees(checked.want, tables)) {
      return { ok: false, errorCode: "token_decimals_mismatch" };
    }
    const prepared = { ok: true, summary: checked.summary, detail: checked.detail, tokens: tokenLine(checked.tokenEntries), target: req.to };
    if (step === void 0) {
      return prepared;
    }
    return { ...prepared, summary: `Step ${String(step.index)} of ${String(step.count)}: ${checked.summary}`, step };
  }

  // web/src/disable.ts
  var DELEGATION_MANAGER = "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3";
  var SELECTOR_DISABLE = "49934047";
  var WORD = 64;
  var MAX_CAVEATS = 16;
  var ZERO_ADDRESS2 = "0".repeat(40);
  var MIN_GAS2 = 21000n;
  var MAX_GAS2 = 1n << 24n;
  var MAX_TOKEN_DECIMALS2 = 77;
  var MAX_UINT2562 = (1n << 256n) - 1n;
  var SYMBOL_FORM2 = /^[A-Za-z0-9]{1,16}$/;
  var X402_ENFORCERS = [
    "474e3ae7e169e940607cc624da8a15eb120139ab",
    // ERC20PeriodTransferEnforcer
    "92bf12322527caa612fd31a0e810472bbb106a8f",
    // ValueLteEnforcer
    "1046bb45c8d673d4ea75321280db34899413c069",
    // TimestampEnforcer
    "de4f2fac4b3d87a1d9953ca5fc09fca7f366254f"
    // NonceEnforcer
  ];
  function addressHex(raw) {
    return typeof raw === "string" && /^0x[0-9a-fA-F]{40}$/.test(raw) ? raw.slice(2).toLowerCase() : null;
  }
  function quantity(raw) {
    return typeof raw === "string" && /^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw) ? BigInt(raw) : null;
  }
  var Reader = class {
    constructor(hex) {
      this.hex = hex;
    }
    get byteLength() {
      return this.hex.length / 2;
    }
    word(at) {
      if (!Number.isSafeInteger(at) || at < 0 || (at + 32) * 2 > this.hex.length) {
        return null;
      }
      return this.hex.slice(at * 2, at * 2 + WORD);
    }
    // A length or offset: it may not point past the end of the data.
    small(at) {
      const w = this.word(at);
      if (w === null) {
        return null;
      }
      const v = BigInt("0x" + w);
      return v > BigInt(this.byteLength) ? null : Number(v);
    }
    address(at) {
      const w = this.word(at);
      return w === null || w.slice(0, 24) !== "0".repeat(24) ? null : w.slice(24);
    }
    bytesAt(at) {
      const n = this.small(at);
      if (n === null || at + 32 + n > this.byteLength) {
        return null;
      }
      return this.hex.slice((at + 32) * 2, (at + 32 + n) * 2);
    }
    array(at, maxN) {
      const n = this.small(at);
      if (n === null || n > maxN) {
        return null;
      }
      const base = at + 32;
      const starts = [];
      for (let i = 0; i < n; i++) {
        const off = this.small(base + i * 32);
        if (off === null) {
          return null;
        }
        starts.push(base + off);
      }
      return starts;
    }
  };
  function readDelegation(r, at) {
    const delegate = r.address(at);
    const delegator = r.address(at + 32);
    const authority = r.word(at + 64);
    const caveatsOff = r.small(at + 96);
    const salt = r.word(at + 128);
    const signatureOff = r.small(at + 160);
    if (delegate === null || delegator === null || authority === null || caveatsOff === null || salt === null || signatureOff === null) {
      return null;
    }
    const signature = r.bytesAt(at + signatureOff);
    const starts = r.array(at + caveatsOff, MAX_CAVEATS);
    if (signature === null || starts === null) {
      return null;
    }
    const caveats = [];
    for (const s of starts) {
      const enforcer = r.address(s);
      const termsOff = r.small(s + 32);
      const argsOff = r.small(s + 64);
      if (enforcer === null || termsOff === null || argsOff === null) {
        return null;
      }
      const terms = r.bytesAt(s + termsOff);
      const args = r.bytesAt(s + argsOff);
      if (terms === null || args === null) {
        return null;
      }
      caveats.push({ enforcer, terms, args });
    }
    return { delegate, delegator, authority, caveats, salt, signature };
  }
  function encInt(n) {
    return n.toString(16).padStart(WORD, "0");
  }
  function encBytes(b) {
    const pad = (WORD - b.length % WORD) % WORD;
    return encInt(b.length / 2) + b + "0".repeat(pad);
  }
  function encTuple(heads, tails) {
    let head = "";
    let tail = "";
    const size = 32 * heads.length;
    heads.forEach((h, i) => {
      const t = tails[i];
      if (t === null || t === void 0) {
        head += h ?? "";
        return;
      }
      head += encInt(size + tail.length / 2);
      tail += t;
    });
    return head + tail;
  }
  function encArray(elems) {
    return encInt(elems.length) + encTuple(elems.map(() => null), elems);
  }
  function encDelegation(d) {
    const caveats = d.caveats.map((c) => encTuple(["0".repeat(24) + c.enforcer, null, null], [null, encBytes(c.terms), encBytes(c.args)]));
    return encTuple(
      ["0".repeat(24) + d.delegate, "0".repeat(24) + d.delegator, d.authority, null, d.salt, null],
      [null, null, null, encArray(caveats), null, encBytes(d.signature)]
    );
  }
  function decodeDisable(dataHex) {
    if (typeof dataHex !== "string" || !/^0x(?:[0-9a-fA-F]{2})+$/.test(dataHex)) {
      return null;
    }
    const data = dataHex.slice(2).toLowerCase();
    if (data.slice(0, 8) !== SELECTOR_DISABLE) {
      return null;
    }
    const r = new Reader(data.slice(8));
    const off = r.small(0);
    const d = off === null ? null : readDelegation(r, off);
    if (d === null || SELECTOR_DISABLE + encTuple([null], [encDelegation(d)]) !== data) {
      return null;
    }
    return d;
  }
  function formatUnits2(value, decimals) {
    const base = 10n ** BigInt(decimals);
    const fraction = (value % base).toString().padStart(decimals, "0").replace(/0+$/, "");
    const whole = (value / base).toString();
    return fraction === "" ? whole : `${whole}.${fraction}`;
  }
  function count2(n, unit) {
    return `${String(n)} ${unit}${n === 1 ? "" : "s"}`;
  }
  function period(seconds) {
    if (seconds === 0) {
      return "in total";
    }
    for (const [size, unit] of [
      [86400, "day"],
      [3600, "hour"],
      [60, "minute"]
    ]) {
      if (seconds % size === 0) {
        return `every ${count2(seconds / size, unit)}`;
      }
    }
    return `every ${count2(seconds, "second")}`;
  }
  function utcTime2(unixSeconds) {
    return new Date(unixSeconds * 1e3).toISOString().replace("T", " ").replace(".000Z", " UTC");
  }
  function matchesX402Budget(d, amount, periodSeconds, expiresAt) {
    if (d.delegate === ZERO_ADDRESS2 || d.delegate === d.delegator || d.authority !== "f".repeat(WORD) || d.caveats.length !== X402_ENFORCERS.length || d.caveats.some((c, i) => c.enforcer !== X402_ENFORCERS[i] || c.args !== "")) {
      return false;
    }
    const [spend, value, timestamp, nonce] = d.caveats;
    if (!spend || !value || !timestamp || !nonce || spend.terms.length !== 40 + 3 * WORD || value.terms !== "0".repeat(WORD) || timestamp.terms.length !== WORD || nonce.terms.length !== WORD) {
      return false;
    }
    const token = spend.terms.slice(0, 40);
    const amountWord2 = BigInt("0x" + spend.terms.slice(40, 40 + WORD));
    const periodWord = BigInt("0x" + spend.terms.slice(40 + WORD, 40 + 2 * WORD));
    const start = BigInt("0x" + spend.terms.slice(40 + 2 * WORD));
    const expiry2 = BigInt(expiresAt);
    return token !== ZERO_ADDRESS2 && token !== d.delegate && token !== d.delegator && amountWord2 === amount && periodWord === BigInt(periodSeconds) && start > 0n && start < expiry2 && BigInt("0x" + timestamp.terms) === expiry2;
  }
  function describeTerms(t, d) {
    if (t === null || typeof t !== "object") {
      return null;
    }
    const amount = typeof t.amount === "string" && /^[1-9][0-9]{0,77}$/.test(t.amount) && BigInt(t.amount) <= MAX_UINT2562 ? BigInt(t.amount) : null;
    const { asset, decimals, periodSeconds, expiresAt } = t;
    if (typeof asset !== "string" || !SYMBOL_FORM2.test(asset) || amount === null || t.x402 !== void 0 && typeof t.x402 !== "boolean" || !Number.isInteger(decimals) || decimals < 0 || decimals > MAX_TOKEN_DECIMALS2 || asset.toUpperCase() === "ETH" && decimals !== 18 || !Number.isSafeInteger(periodSeconds) || periodSeconds < 0 || !Number.isSafeInteger(expiresAt) || expiresAt <= 0) {
      return null;
    }
    let purpose;
    if (t.x402) {
      const maxDateSeconds = 864e10;
      if (t.recipient !== "" || asset.toUpperCase() === "ETH" || periodSeconds === 0 || expiresAt > maxDateSeconds || !matchesX402Budget(d, amount, periodSeconds, expiresAt)) {
        return null;
      }
      purpose = "for x402 payments";
    } else {
      const recipient = addressHex(t.recipient);
      if (recipient === null || recipient === ZERO_ADDRESS2 || recipient === d.delegator) {
        return null;
      }
      purpose = `to ${t.recipient}`;
    }
    return `Terms from Access Layer: up to ${formatUnits2(amount, decimals)} ${asset} ${period(periodSeconds)} ${purpose}, until ${utcTime2(expiresAt)}.`;
  }
  function prepareDisableGrant(s) {
    const from = s === null || typeof s !== "object" ? null : addressHex(s.from);
    if (s === null || typeof s !== "object" || from === null || from === ZERO_ADDRESS2) {
      return { ok: false, errorCode: "invalid_session_payload" };
    }
    if (addressHex(s.to) !== DELEGATION_MANAGER.slice(2).toLowerCase()) {
      return { ok: false, errorCode: "disable_target_mismatch" };
    }
    if (s.valueHex !== "0x0") {
      return { ok: false, errorCode: "disable_value_nonzero" };
    }
    const d = decodeDisable(s.dataHex);
    if (d === null) {
      return { ok: false, errorCode: "calldata_not_canonical" };
    }
    if (d.delegator !== from) {
      return { ok: false, errorCode: "delegator_not_sender" };
    }
    const gas = quantity(s.gasHex);
    if (gas === null || gas < MIN_GAS2 || gas > MAX_GAS2) {
      return { ok: false, errorCode: "invalid_gas_hint" };
    }
    if (addressHex(s.delegate) !== d.delegate) {
      return { ok: false, errorCode: "payload_view_mismatch" };
    }
    const detail = describeTerms(s.terms, d);
    if (detail === null) {
      return { ok: false, errorCode: "invalid_grant_terms" };
    }
    return {
      ok: true,
      summary: `Revoke the ${s.terms.x402 ? "x402 budget" : "spending permission"} you gave to session key ${s.delegate}`,
      detail,
      target: `DelegationManager ${DELEGATION_MANAGER}`
    };
  }

  // web/src/pairs.ts
  function allowanceSpends(c) {
    switch (c.kind) {
      case "uniswap_v3_exact_in":
      case "uniswap_v2_tokens_for_eth":
        return [{ token: c.tokenIn, amount: c.amountIn, spender: c.target }];
      case "uniswap_v3_exact_out":
        return [{ token: c.tokenIn, amount: c.maxIn, spender: c.target }];
      case "aave_supply":
      case "aave_repay":
      case "wsteth_wrap":
      case "cctp_burn_with_hook":
        return [{ token: c.token, amount: c.amount, spender: c.target }];
      case "v3_mint":
      case "v3_increase": {
        const out = [];
        if (c.amount0 !== void 0) out.push({ token: c.tokenIn, amount: c.amount0, spender: c.target });
        if (c.amount1 !== void 0) out.push({ token: c.tokenOut, amount: c.amount1, spender: c.target });
        return out;
      }
      default:
        return null;
    }
  }
  function spendCanUseLess(c) {
    return c.kind === "uniswap_v3_exact_out" || c.kind === "aave_repay" || c.kind === "v3_mint" || c.kind === "v3_increase";
  }
  function isRevokeOf(c, token, spender) {
    return c !== void 0 && c.kind === "erc20_approve" && c.amount === 0n && c.token === token && c.spender === spender;
  }
  function isApproval(c) {
    return c !== void 0 && c.kind === "erc20_approve" && c.amount !== void 0 && c.amount !== 0n;
  }
  function approvalPairsHold(calls) {
    const cleanup = /* @__PURE__ */ new Set();
    for (let i = 0; i < calls.length; i++) {
      const c = calls[i];
      if (c === void 0 || c.kind !== "erc20_approve") {
        continue;
      }
      if (!isApproval(c)) {
        if (!cleanup.has(i)) {
          return false;
        }
        continue;
      }
      let k = 1;
      while (isApproval(calls[i + k])) {
        k++;
      }
      const next = calls[i + k];
      const spends = next === void 0 ? null : allowanceSpends(next);
      if (next === void 0 || spends === null || spends.length !== k || k === 2 && calls[i]?.token === calls[i + 1]?.token) {
        return false;
      }
      for (const [j, sp] of spends.entries()) {
        const a = calls[i + j];
        if (a === void 0 || sp.token !== void 0 && sp.token !== a.token || sp.spender !== a.spender || sp.amount !== a.amount) {
          return false;
        }
      }
      if (spendCanUseLess(next)) {
        for (let j = 0; j < k; j++) {
          const a = calls[i + j];
          const at = i + 2 * k - j;
          if (a === void 0 || !isRevokeOf(calls[at], a.token, a.spender)) {
            return false;
          }
          cleanup.add(at);
        }
      }
      i += k - 1;
    }
    return true;
  }
  function prepareSendCalls(req, nowMs, chainId) {
    const from = req === null || typeof req !== "object" ? null : senderOf(req.from);
    if (from === null || !Array.isArray(req.calls) || req.calls.length < MIN_BATCH_CALLS || req.calls.length > MAX_BATCH_CALLS || !Number.isFinite(nowMs)) {
      return { ok: false, errorCode: "invalid_session_payload" };
    }
    const tables = parseTables(req.roles, req.tokens);
    if (tables === null) {
      return { ok: false, errorCode: "invalid_session_payload" };
    }
    if (!rolesPinned(tables.roles, chainId)) {
      return { ok: false, errorCode: "role_not_pinned" };
    }
    const fields = [];
    const want = /* @__PURE__ */ new Map();
    const lines = [];
    const entries = [];
    const targets = [];
    for (const [i, call] of req.calls.entries()) {
      const checked = checkCall(call, from, tables, nowMs);
      if (!checked.ok) {
        return checked;
      }
      for (const [address, decimals] of checked.want) {
        if (want.has(address) && want.get(address) !== decimals) {
          return { ok: false, errorCode: "token_decimals_mismatch" };
        }
        want.set(address, decimals);
      }
      fields.push(checked.fields);
      lines.push(`${String(i + 1)}. ${checked.summary}`);
      entries.push(...checked.tokenEntries.filter((e) => !entries.includes(e)));
      if (!targets.includes(call.to)) {
        targets.push(call.to);
      }
    }
    if (!approvalPairsHold(fields)) {
      return { ok: false, errorCode: "approval_not_paired" };
    }
    if (!tokenTableAgrees(want, tables)) {
      return { ok: false, errorCode: "token_decimals_mismatch" };
    }
    return {
      ok: true,
      summary: `Send ${String(req.calls.length)} contract calls together. All of them go through, or none does.`,
      detail: lines.join("\n"),
      tokens: tokenLine(entries),
      target: `${targets.length === 1 ? "Contract" : "Contracts"}: ${targets.join(", ")}`
    };
  }

  // web/src/morpho.ts
  var ZERO_ADDRESS3 = "0x0000000000000000000000000000000000000000";
  var MAX_UINT2563 = (1n << 256n) - 1n;
  var APPROVAL_CAP = 1n << 128n;
  function normalizeAddress(raw) {
    return typeof raw === "string" && /^0x[0-9a-fA-F]{40}$/.test(raw) ? raw.toLowerCase() : null;
  }
  function wordUint(hex) {
    return /^[0-9a-f]{1,64}$/.test(hex) ? BigInt("0x" + hex) : -1n;
  }
  function parseHexUint256(raw) {
    if (typeof raw !== "string" || !/^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw)) return null;
    const v = BigInt(raw);
    return v <= MAX_UINT2563 ? v : null;
  }
  function parseDecimalUint256(raw) {
    if (typeof raw !== "string" || !/^(?:0|[1-9][0-9]{0,77})$/.test(raw)) return null;
    const v = BigInt(raw);
    return v <= MAX_UINT2563 ? v : null;
  }
  var MORPHO_BLUE = "0xd011ee229e7459ba1ddd22631ef7bf528d424a14";
  var MORPHO_IRM = "0x8c5ddcd3f601c91d1bf51c8ec26066010acaba7c";
  var MORPHO_VAULTS = /* @__PURE__ */ new Set([
    "0x74e591d403ac4d47d8f3fae9bf77b271aa807fca",
    "0xa576d84ae7c0fc499ec5a94bfc7f876976b1d088",
    "0xf0ef1686a0c408ddb5ad0a62a0e88e0864eaf8b3",
    "0xa359e60f9d0d76e727cfd390b03435846be7b8c1"
    // Vault V2
  ]);
  var MORPHO_TOKENS = /* @__PURE__ */ new Set([
    "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238",
    "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8",
    "0xfff9976782d46cc05630d1f6ebab18b2324d6b14"
  ]);
  var MORPHO_VAULT_FACTORY = "0x98cbfe4053ad6778e0e3435943ac821f565d0b03";
  var MORPHO_ORACLE = "0xc28ba0dddfb304352c9455211e7686820d35b9c4";
  var MORPHO_RESERVED = /* @__PURE__ */ new Set([
    MORPHO_BLUE,
    MORPHO_IRM,
    MORPHO_VAULT_FACTORY,
    MORPHO_ORACLE,
    "0xb3fe2d5f8af90f194b01db546397058fcebb85d1",
    "0xa6c843fc53aaf6ef1d173c4710b26419667bf6cd",
    ...MORPHO_TOKENS,
    ...MORPHO_VAULTS
  ]);
  var morphoWord = (a) => "0".repeat(24) + a.slice(2);
  var morphoLLTV = (permille) => (permille * 1000000000000000n).toString(16).padStart(64, "0");
  var morphoMarket = (loan, oracle, permille) => morphoWord(loan) + morphoWord("0xfff9976782d46cc05630d1f6ebab18b2324d6b14") + morphoWord(oracle) + morphoWord(MORPHO_IRM) + morphoLLTV(permille);
  var MORPHO_MARKETS = /* @__PURE__ */ new Set([
    morphoMarket("0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8", "0xff74a867124d6052daa2e91b945ca7560f5288b7", 860n),
    ...["0x1c7d4b196cb0c7b01d743fbc6116a902379c7238", "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8"].flatMap((loan) => [385n, 625n, 770n, 860n, 915n, 945n, 965n, 980n].map((p) => morphoMarket(loan, MORPHO_ORACLE, p)))
  ]);
  var MORPHO_IDS = /* @__PURE__ */ new Set([
    "e8928bf4c728fc9d62ce5d6d27d624bb3b1e629f52fd328eeaf9c95edaa5c3c9",
    "8b3c567cc51666b68d4f877be2c48411cccdc015b8269a4cfea4f3dc5e490d26",
    "4ac6d5d76923945f7dd7354ee66364a2ad720a538da5ea87ce71a35867619a8d",
    "e73c28cc082a88c884f1da35d1dbefac24998638af8ce63af50f92af0752ef1e",
    "2bba57f795a08e02efef2be232d23391221ea32ebf5d984f293a667e20be2409",
    "9777bee3e18d8f0907f6a73720f0a2d67cb78b6f9256f148f8e6cde1962ced73",
    "0d8682683b65eeda0c2131b089a62247edc363c56314cd63caf47de9127f5a2d",
    "3336adeb00b1dbb6cb9dd23ce0b52599d5e451c5f75360fbae48102648893a75",
    "6e2e6509cfe0433038a2eb0733812d30b44d563adbcea4f08cf241c47948177e",
    "674cf5731362608a284f16e360e4e21251c041a4201e9f1b2861a7bb6484ae13",
    "53d21b8ddd4b850bfc72a983edc46913f74191e34cc2cdf3e1f25b2eb9df3702",
    "5eb0ffcf73e2f4ad2154c13793cccfe12909d34bb5077759a6280d486517242f",
    "9b6046ce153bf5873b032cec410b3d3e66bdd7caa9ba80a9dba660d96400a118",
    "adaa677149c331abf9d2f4ba3e9fb09f50baa7d5c162b08304c4e06991e2d530",
    "2c84ff90e7c05a7e31fea3010065a63eac12a59f304a747535dd642b8c36418b",
    "95a07bf34b5e6e8b31be61ab059b9206844b0212f1ed77e4ff8b0ed653cdb5c7",
    "387940b567ef6ad3b66bb2023f0a2ab55c227ee406de36677d23477f5741c8b5"
  ]);
  var MORPHO_SEL = {
    approve: "095ea7b3",
    deposit: "6e553f65",
    vaultWithdraw: "b460af94",
    redeem: "ba087652",
    supply: "a99aad89",
    withdraw: "5c2bea49",
    supplyCollateral: "238d6579",
    withdrawCollateral: "8720316d",
    borrow: "50d8cd4b",
    repay: "20b76e81",
    createMarket: "8c1358a2",
    liquidate: "d8eabcb8",
    createMetaMorpho: "b5102025",
    submitCap: "3b24c2bf",
    acceptCap: "6fda3868",
    setSupplyQueue: "2acc56f9",
    reallocate: "7299aa31",
    setFee: "69fe0e2d",
    setFeeRecipient: "e74b981b",
    setName: "c47f0027",
    setSymbol: "b84c8246"
  };
  var MORPHO_CURATION = /* @__PURE__ */ new Set([
    "morpho_vault_cap",
    "morpho_vault_accept_cap",
    "morpho_vault_queue",
    "morpho_vault_reallocate",
    "morpho_vault_fee_recipient",
    "morpho_vault_fee",
    "morpho_vault_name",
    "morpho_vault_symbol"
  ]);
  function morphoCreateVaultOK(data, me) {
    if (!data.startsWith(MORPHO_SEL.createMetaMorpho)) return false;
    const body = data.slice(8);
    const w = (off) => off * 2 + 64 <= body.length ? wordUint(body.slice(off * 2, off * 2 + 64)) : -1n;
    if (body.length < 6 * 64 || body.slice(0, 64) !== me || w(32) > 1209600n || w(32) < 0n || !body.slice(128, 152).match(/^0+$/) || !MORPHO_TOKENS.has("0x" + body.slice(152, 192))) return false;
    return morphoStringsOK(body, 96, 192, 2);
  }
  function morphoStringsOK(body, head, end, count3) {
    const w = (off) => off * 2 + 64 <= body.length ? wordUint(body.slice(off * 2, off * 2 + 64)) : -1n;
    for (let i = 0; i < count3; i++) {
      if (w(head + i * 32) !== BigInt(end)) return false;
      const len = w(end);
      if (len <= 0n || len > 48n) return false;
      const n = Number(len), padded = Math.ceil(n / 32) * 32;
      if ((end + 32 + padded) * 2 > body.length) return false;
      const bytes = body.slice((end + 32) * 2, (end + 32 + padded) * 2);
      for (let j = 0; j < padded; j++) {
        const c = parseInt(bytes.slice(j * 2, j * 2 + 2), 16);
        if (j < n && (c < 32 || c > 126 || c === 34 || c === 92 || c === 96)) return false;
        if (j >= n && c !== 0) return false;
      }
      end += 32 + padded;
    }
    return end * 2 === body.length;
  }
  var MORPHO_PINNED_VAULT_ASSET = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
  var MORPHO_TOKEN_INFO = {
    "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238": { symbol: "USDC", decimals: 6 },
    "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8": { symbol: "Aave USDC", decimals: 6 },
    "0xfff9976782d46cc05630d1f6ebab18b2324d6b14": { symbol: "WETH", decimals: 18 }
  };
  function morphoSummaryMatchesCalldata(summary, target, data) {
    const word = (i) => 8 + (i + 1) * 64 <= data.length ? data.slice(8 + i * 64, 8 + (i + 1) * 64) : "";
    const wordAddr = (i) => {
      const w = word(i);
      return w.length === 64 && w.startsWith("0".repeat(24)) ? "0x" + w.slice(24) : null;
    };
    const wordNum = (i) => {
      const w = word(i);
      if (w.length !== 64) return null;
      const v = wordUint(w);
      return v >= 0n ? v : null;
    };
    const matchesToken = (tok) => {
      const meta = tok ? MORPHO_TOKEN_INFO[tok] : void 0;
      return meta !== void 0 && summary.asset === meta.symbol && summary.decimals === meta.decimals;
    };
    const matchesAnyToken = () => Object.values(MORPHO_TOKEN_INFO).some((meta) => summary.asset === meta.symbol && summary.decimals === meta.decimals);
    switch (summary.kind) {
      case "morpho_approve":
      case "morpho_approve_vault": {
        const amt = wordNum(1);
        return amt !== null && matchesToken(target) && amt.toString() === summary.amount;
      }
      case "morpho_vault_deposit":
      case "morpho_vault_withdraw":
      case "morpho_vault_redeem": {
        const amt = wordNum(0);
        return amt !== null && matchesToken(MORPHO_PINNED_VAULT_ASSET) && amt.toString() === summary.amount;
      }
      case "morpho_myvault_deposit":
      case "morpho_myvault_withdraw":
      case "morpho_myvault_redeem": {
        const amt = wordNum(0);
        return amt !== null && matchesAnyToken() && amt.toString() === summary.amount;
      }
      case "morpho_supply":
      case "morpho_borrow": {
        const amt = wordNum(5);
        return amt !== null && matchesToken(wordAddr(0)) && amt.toString() === summary.amount;
      }
      case "morpho_withdraw":
      case "morpho_repay": {
        const assets = wordNum(5);
        const shares = wordNum(6);
        const amt = assets !== null && assets > 0n ? assets : shares;
        return amt !== null && matchesToken(wordAddr(0)) && amt.toString() === summary.amount;
      }
      case "morpho_collateral_supply":
      case "morpho_collateral_withdraw": {
        const amt = wordNum(5);
        return amt !== null && matchesToken(wordAddr(1)) && amt.toString() === summary.amount;
      }
      case "morpho_market_create":
      case "morpho_liquidate":
        return matchesToken(wordAddr(0));
      case "morpho_vault_create":
        return matchesToken(wordAddr(2));
      default:
        return matchesAnyToken();
    }
  }
  function morphoApprovalSpec(kind, dataHex) {
    const data = dataHex.toLowerCase().slice(2);
    const word = (i) => 8 + (i + 1) * 64 <= data.length ? data.slice(8 + i * 64, 8 + (i + 1) * 64) : "";
    const wordAddr = (i) => {
      const w = word(i);
      return w.length === 64 && w.startsWith("0".repeat(24)) ? "0x" + w.slice(24) : null;
    };
    const wordNum = (i) => {
      const w = word(i);
      if (w.length !== 64) return null;
      const v = wordUint(w);
      return v >= 0n ? v : null;
    };
    switch (kind) {
      case "morpho_vault_deposit":
        return { canApprove: true, token: MORPHO_PINNED_VAULT_ASSET, exact: wordNum(0), allowReset: false };
      case "morpho_myvault_deposit":
        return { canApprove: true, token: null, exact: wordNum(0), allowReset: false };
      case "morpho_supply": {
        const token = wordAddr(0);
        return token ? { canApprove: true, token, exact: wordNum(5), allowReset: false } : { canApprove: false, token: null, exact: null, allowReset: false };
      }
      case "morpho_collateral_supply": {
        const token = wordAddr(1);
        return token ? { canApprove: true, token, exact: wordNum(5), allowReset: false } : { canApprove: false, token: null, exact: null, allowReset: false };
      }
      case "morpho_repay": {
        const token = wordAddr(0);
        if (!token) return { canApprove: false, token: null, exact: null, allowReset: false };
        const assets = wordNum(5);
        return { canApprove: true, token, exact: assets !== null && assets > 0n ? assets : null, allowReset: true };
      }
      case "morpho_liquidate": {
        const token = wordAddr(0);
        return token ? { canApprove: true, token, exact: null, allowReset: true } : { canApprove: false, token: null, exact: null, allowReset: false };
      }
      default:
        return { canApprove: false, token: null, exact: null, allowReset: false };
    }
  }
  function verifyMorphoBatch(calls) {
    const first = calls[0];
    if (!first) return false;
    const kinds = calls.map((c) => c.summary.kind);
    if (kinds.some((k) => k === "morpho_market_create" || k === "morpho_vault_create")) return false;
    const curation = kinds.filter((k) => MORPHO_CURATION.has(k)).length;
    if (curation > 0) {
      const vault = normalizeAddress(first.to);
      return curation === calls.length && calls.length <= 4 && calls.every((c) => normalizeAddress(c.to) === vault);
    }
    const isApproval2 = (k) => k === "morpho_approve" || k === "morpho_approve_vault";
    const actions = kinds.flatMap((k, i) => k.startsWith("morpho_") && !isApproval2(k) ? [i] : []);
    const action = actions[0];
    const actionCall = action === void 0 ? void 0 : calls[action];
    if (actions.length !== 1 || action === void 0 || !actionCall) return false;
    const target = normalizeAddress(actionCall.to), kind = actionCall.summary.kind;
    const spec = morphoApprovalSpec(kind, actionCall.dataHex);
    let preCount = 0, postCount = 0;
    let preToken = "", postToken = "";
    let preAsset;
    let preDecimals;
    let preAmount = -1n;
    for (let i = 0; i < calls.length; i++) {
      const c = calls[i];
      if (!c) return false;
      const k = c.summary.kind;
      if (i === action) continue;
      if (k === "weth_wrap") {
        if (i !== 0) return false;
        continue;
      }
      if (!isApproval2(k)) return false;
      if (!spec.canApprove) return false;
      const callToken = normalizeAddress(c.to);
      const data = c.dataHex.toLowerCase().slice(2);
      const spender = "0x" + data.slice(8 + 24, 8 + 64), amount = wordUint(data.slice(72, 136));
      if (!callToken || spender !== target) return false;
      if (spec.token !== null && callToken !== spec.token) return false;
      if (k === "morpho_approve_vault" && (kind !== "morpho_myvault_deposit" || i > action)) return false;
      if (i > action) {
        if (amount !== 0n || !spec.allowReset) return false;
        postCount++;
        postToken = callToken;
      } else {
        if (amount <= 0n) return false;
        preCount++;
        preToken = callToken;
        preAsset = c.summary.asset;
        preDecimals = c.summary.decimals;
        preAmount = amount;
      }
    }
    if (preCount > 1 || postCount > 1) return false;
    if (preCount === 1 && postCount === 1 && preToken !== postToken) return false;
    if (preCount === 1) {
      if (kind === "morpho_myvault_deposit" && (actionCall.summary.asset !== preAsset || actionCall.summary.decimals !== preDecimals)) {
        return false;
      }
      const hasReset = postCount === 1 && spec.allowReset && preToken === postToken;
      if (spec.exact === null) {
        if (!hasReset) return false;
      } else if (!hasReset && preAmount !== spec.exact) {
        return false;
      }
    }
    return true;
  }
  function verifyMorpho(call, owner, chain) {
    const summary = call.summary;
    const target = normalizeAddress(call.to);
    if (chain !== 11155111 || !target || parseHexUint256(call.valueHex) !== 0n || call.dataHex.toLowerCase() !== summary.lpData || !/^0x[0-9a-f]+$/i.test(call.dataHex)) return false;
    const data = call.dataHex.toLowerCase().slice(2);
    const word = (i) => data.slice(8 + i * 64, 8 + (i + 1) * 64);
    const number = (i) => wordUint(word(i));
    const shape = (sel, words) => data.startsWith(sel) && data.length === 8 + words * 64;
    const me = morphoWord(owner);
    const pinned = () => MORPHO_MARKETS.has(data.slice(8, 8 + 5 * 64));
    const oneOf = (a, b) => a > 0n !== b > 0n;
    const ownVault = target !== ZERO_ADDRESS3 && !MORPHO_RESERVED.has(target);
    const emptyBytesAt = (i) => number(i) === BigInt((i + 1) * 32) && number(i + 1) === 0n;
    if (summary.kind !== "morpho_approve" && summary.kind !== "morpho_approve_vault" && normalizeAddress(summary.recipient) !== owner) return false;
    let valid = false;
    switch (summary.kind) {
      case "morpho_approve": {
        const amount = parseDecimalUint256(summary.amount);
        const spender = "0x" + word(0).slice(24);
        valid = MORPHO_TOKENS.has(target) && shape(MORPHO_SEL.approve, 2) && word(0).startsWith("0".repeat(24)) && (spender === MORPHO_BLUE || MORPHO_VAULTS.has(spender)) && amount !== null && amount < APPROVAL_CAP && number(1) === amount;
        break;
      }
      case "morpho_vault_deposit":
        valid = MORPHO_VAULTS.has(target) && shape(MORPHO_SEL.deposit, 2) && number(0) > 0n && word(1) === me;
        break;
      case "morpho_vault_withdraw":
        valid = MORPHO_VAULTS.has(target) && shape(MORPHO_SEL.vaultWithdraw, 3) && number(0) > 0n && word(1) === me && word(2) === me;
        break;
      case "morpho_vault_redeem":
        valid = MORPHO_VAULTS.has(target) && shape(MORPHO_SEL.redeem, 3) && number(0) > 0n && word(1) === me && word(2) === me;
        break;
      case "morpho_supply":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.supply, 10) && pinned() && number(5) > 0n && number(6) === 0n && word(7) === me && emptyBytesAt(8);
        break;
      case "morpho_withdraw":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.withdraw, 9) && pinned() && oneOf(number(5), number(6)) && word(7) === me && word(8) === me;
        break;
      case "morpho_collateral_supply":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.supplyCollateral, 9) && pinned() && number(5) > 0n && word(6) === me && emptyBytesAt(7);
        break;
      case "morpho_collateral_withdraw":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.withdrawCollateral, 8) && pinned() && number(5) > 0n && word(6) === me && word(7) === me;
        break;
      case "morpho_borrow":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.borrow, 9) && pinned() && number(5) > 0n && number(6) === 0n && word(7) === me && word(8) === me;
        break;
      case "morpho_repay":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.repay, 10) && pinned() && oneOf(number(5), number(6)) && word(7) === me && emptyBytesAt(8);
        break;
      case "morpho_market_create":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.createMarket, 5) && pinned();
        break;
      case "morpho_liquidate":
        valid = target === MORPHO_BLUE && shape(MORPHO_SEL.liquidate, 10) && pinned() && word(5).startsWith("0".repeat(24)) && /[1-9a-f]/.test(word(5)) && oneOf(number(6), number(7)) && emptyBytesAt(8);
        break;
      case "morpho_vault_create":
        valid = target === MORPHO_VAULT_FACTORY && morphoCreateVaultOK(data, me);
        break;
      case "morpho_approve_vault": {
        const amount = parseDecimalUint256(summary.amount);
        const spender = "0x" + word(0).slice(24);
        valid = MORPHO_TOKENS.has(target) && shape(MORPHO_SEL.approve, 2) && word(0).startsWith("0".repeat(24)) && !MORPHO_RESERVED.has(spender) && /[1-9a-f]/.test(word(0)) && amount !== null && amount > 0n && amount < APPROVAL_CAP && number(1) === amount;
        break;
      }
      case "morpho_myvault_deposit":
        valid = ownVault && shape(MORPHO_SEL.deposit, 2) && number(0) > 0n && word(1) === me;
        break;
      case "morpho_myvault_withdraw":
        valid = ownVault && shape(MORPHO_SEL.vaultWithdraw, 3) && number(0) > 0n && word(1) === me && word(2) === me;
        break;
      case "morpho_myvault_redeem":
        valid = ownVault && shape(MORPHO_SEL.redeem, 3) && number(0) > 0n && word(1) === me && word(2) === me;
        break;
      case "morpho_vault_cap":
        valid = ownVault && shape(MORPHO_SEL.submitCap, 6) && pinned() && number(5) < 1n << 184n;
        break;
      case "morpho_vault_accept_cap":
        valid = ownVault && shape(MORPHO_SEL.acceptCap, 5) && pinned();
        break;
      case "morpho_vault_queue": {
        const len = number(1);
        if (!ownVault || number(0) !== 32n || len < 1n || len > 30n || !shape(MORPHO_SEL.setSupplyQueue, 2 + Number(len))) return false;
        for (let i = 0; i < Number(len); i++) if (!MORPHO_IDS.has(word(2 + i))) return false;
        valid = true;
        break;
      }
      case "morpho_vault_reallocate": {
        const len = number(1);
        if (!ownVault || number(0) !== 32n || len < 2n || len > 30n || !shape(MORPHO_SEL.reallocate, 2 + 6 * Number(len))) return false;
        for (let i = 0; i < Number(len); i++) {
          const at = 8 + (2 + 6 * i) * 64;
          if (!MORPHO_MARKETS.has(data.slice(at, at + 5 * 64))) return false;
        }
        valid = true;
        break;
      }
      case "morpho_vault_fee_recipient":
        valid = ownVault && shape(MORPHO_SEL.setFeeRecipient, 1) && word(0) === me;
        break;
      case "morpho_vault_fee":
        valid = ownVault && shape(MORPHO_SEL.setFee, 1) && number(0) <= 500000000000000000n;
        break;
      case "morpho_vault_name":
        valid = ownVault && data.startsWith(MORPHO_SEL.setName) && morphoStringsOK(data.slice(8), 0, 32, 1);
        break;
      case "morpho_vault_symbol":
        valid = ownVault && data.startsWith(MORPHO_SEL.setSymbol) && morphoStringsOK(data.slice(8), 0, 32, 1);
        break;
      default:
        return false;
    }
    return valid && morphoSummaryMatchesCalldata(summary, target, data);
  }

  // web/src/chains.ts
  var CHAIN_NAMES = {
    11155111: "Ethereum Sepolia",
    31337: "Local test network",
    84532: "Base Sepolia",
    11155420: "OP Sepolia",
    421614: "Arbitrum Sepolia"
  };
  function chainNameOf(chainId) {
    return CHAIN_NAMES[chainId] ?? `Chain ${chainId}`;
  }
  function addChainSteps(chainId, rpcUrl) {
    const name = chainNameOf(chainId);
    return `Add ${name} manually in your wallet extension:
- Network Name: ${name}
- Chain ID: ${chainId} (0x${chainId.toString(16)})
- RPC URL: ${rpcUrl || "enter your own RPC URL"}
- Currency Symbol: ETH

After adding the network in your wallet, return to Access Layer and retry.`;
  }
  function parseChain(raw) {
    if (typeof raw !== "string" || !/^0x(?:0|[1-9a-f][0-9a-f]{0,12})$/i.test(raw)) {
      return null;
    }
    return Number.parseInt(raw.slice(2), 16);
  }
  async function ensureWalletChain(request, chainId, errorCode, message = () => "") {
    const first = await request("eth_chainId");
    if (parseChain(first) === chainId) {
      return { ok: true, chainIdHex: first };
    }
    const name = chainNameOf(chainId);
    try {
      await request("wallet_switchEthereumChain", [{ chainId: "0x" + chainId.toString(16) }]);
    } catch (err) {
      const errorMessage = message(err) || void 0;
      if (errorCode(err) === 4902) {
        return {
          ok: false,
          errorCode: "4902",
          statusText: `${name} is not in your wallet.`,
          detailText: addChainSteps(chainId, ""),
          errorMessage
        };
      }
      return {
        ok: false,
        errorCode: errorCode(err) === 4001 ? "4001" : "chain_mismatch",
        statusText: `The wallet did not switch to ${name}.`,
        detailText: `Switch your wallet to ${name} (chain ID ${chainId}) and retry from Access Layer.`,
        errorMessage
      };
    }
    const after = await request("eth_chainId");
    if (parseChain(after) !== chainId) {
      return {
        ok: false,
        errorCode: "chain_mismatch",
        statusText: "Wallet network does not match the approved chain.",
        detailText: `Wallet is on ${typeof after === "string" ? after : "unknown"} instead of chain ID ${chainId}. Switch networks and retry.`
      };
    }
    return { ok: true, chainIdHex: after };
  }

  // web/src/bridge.ts
  function loadRailgun() {
    return new Promise((resolve, reject) => {
      const existing = globalThis.AccessLayerRailgun;
      if (existing) {
        resolve(existing);
        return;
      }
      const el = document.createElement("script");
      el.src = "/railgun.js";
      el.onload = () => {
        const mod = globalThis.AccessLayerRailgun;
        if (mod) resolve(mod);
        else reject(new Error("railgun module missing"));
      };
      el.onerror = () => reject(new Error("railgun module failed to load"));
      document.head.appendChild(el);
    });
  }
  var SEQUENTIAL_FALLBACK_TEXT = "Your wallet cannot send these together. They will go one at a time. If one fails, the ones before it stay done.";
  var ALLOWED_RPC_METHODS = /* @__PURE__ */ new Set([
    "eth_requestAccounts",
    "eth_accounts",
    "eth_chainId",
    "wallet_switchEthereumChain",
    "eth_sendTransaction",
    "wallet_getCapabilities",
    "wallet_sendCalls",
    "wallet_getCallsStatus",
    "wallet_requestExecutionPermissions"
  ]);
  var ERC20_TRANSFER_SELECTOR = "0xa9059cbb";
  var ERC20_APPROVE_SELECTOR = "0x095ea7b3";
  var V2_SELL_FOR_ETH_SELECTOR = "0x18cbafe5";
  var ZERO_ADDRESS4 = "0x0000000000000000000000000000000000000000";
  var MAX_UINT2564 = (1n << 256n) - 1n;
  var MIN_BATCH_CALLS2 = 2;
  var MAX_BATCH_CALLS2 = 10;
  var MAX_BATCH_POLLS = 60;
  var BATCH_POLL_INTERVAL_MS = 1e3;
  var BATCH_STATUS_UNKNOWN_TEXT = "The wallet took the batch, but its status is unknown.";
  var BATCH_STATUS_UNKNOWN_DETAIL = "Check the wallet's activity before you try again.";
  function safeRequest(provider, method, params) {
    if (!ALLOWED_RPC_METHODS.has(method)) {
      return Promise.reject(new Error(`RPC method not permitted: ${method}`));
    }
    return params === void 0 ? provider.request({ method }) : provider.request({ method, params });
  }
  function parseNumericCode(val) {
    if (typeof val === "number" && Number.isSafeInteger(val)) {
      return val;
    }
    if (typeof val === "string" && /^-?\d+$/.test(val.trim())) {
      const parsed = Number.parseInt(val.trim(), 10);
      return Number.isSafeInteger(parsed) ? parsed : null;
    }
    return null;
  }
  function extractErrorCode(err) {
    if (!err || typeof err !== "object") {
      return null;
    }
    const rec = err;
    const outer = parseNumericCode(rec.code);
    if (outer !== null && outer !== -32603) {
      return outer;
    }
    const data = rec.data;
    const orig = data?.originalError;
    const origCode = parseNumericCode(orig?.code);
    if (origCode !== null) {
      return origCode;
    }
    const cause = rec.cause;
    const causeCode = parseNumericCode(cause?.code);
    if (causeCode !== null) {
      return causeCode;
    }
    return outer;
  }
  function parseChainHex(raw) {
    if (!/^0x(?:0|[1-9a-f][0-9a-f]{0,12})$/i.test(raw)) {
      return null;
    }
    const parsed = Number.parseInt(raw.slice(2), 16);
    return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : null;
  }
  function normalizeAddress2(raw) {
    if (typeof raw !== "string" || !/^0x[0-9a-fA-F]{40}$/.test(raw)) {
      return null;
    }
    return raw.toLowerCase();
  }
  function isTxHashHex(raw) {
    return typeof raw === "string" && /^0x[0-9a-fA-F]{64}$/.test(raw) && !/^0x0{64}$/i.test(raw);
  }
  function parseHexUint2562(raw) {
    if (typeof raw !== "string" || !/^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw)) {
      return null;
    }
    try {
      const v = BigInt(raw);
      return v >= 0n && v <= MAX_UINT2564 ? v : null;
    } catch {
      return null;
    }
  }
  function parseDecimalUint2562(raw) {
    if (typeof raw !== "string" || !/^(?:0|[1-9][0-9]{0,77})$/.test(raw)) {
      return null;
    }
    try {
      const v = BigInt(raw);
      return v >= 0n && v <= MAX_UINT2564 ? v : null;
    } catch {
      return null;
    }
  }
  function decodeERC20Transfer(dataHex) {
    if (typeof dataHex !== "string" || !/^0x[0-9a-fA-F]{136}$/.test(dataHex)) {
      return null;
    }
    const lower = dataHex.toLowerCase();
    if (lower.slice(0, 10) !== ERC20_TRANSFER_SELECTOR) {
      return null;
    }
    if (lower.slice(10, 34) !== "000000000000000000000000") {
      return null;
    }
    const recipient = "0x" + lower.slice(34, 74);
    if (recipient === ZERO_ADDRESS4) {
      return null;
    }
    try {
      const amount = BigInt("0x" + lower.slice(74, 138));
      if (amount <= 0n || amount > MAX_UINT2564) {
        return null;
      }
      return { recipient, amount };
    } catch {
      return null;
    }
  }
  var APPROVE_SELECTOR = "0x095ea7b3";
  var APPROVAL_CAP2 = 1n << 128n;
  var V2_ROUTER = "0xee567fe1712faf6149d80da1e6934e354124cfe3";
  var SEPOLIA_WETH = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
  var MULTICALL_SELECTOR = "5ae401dc";
  var EXACT_INPUT_SINGLE_SELECTOR = "04e45aaf";
  var UNWRAP_WETH9_SELECTOR = "49404b7c";
  var REFUND_ETH_SELECTOR = "12210e8a";
  var ROUTER_SELF = "0x0000000000000000000000000000000000000002";
  function wordUint2(hex) {
    return BigInt("0x" + hex);
  }
  function wordAddress(hex) {
    return hex.slice(0, 24) === "000000000000000000000000" ? "0x" + hex.slice(24) : null;
  }
  function decodeApprove2(dataHex) {
    if (typeof dataHex !== "string" || !/^0x[0-9a-fA-F]{136}$/.test(dataHex)) {
      return null;
    }
    const lower = dataHex.toLowerCase();
    if (lower.slice(0, 10) !== APPROVE_SELECTOR) {
      return null;
    }
    const spender = wordAddress(lower.slice(10, 74));
    if (!spender || spender === ZERO_ADDRESS4) {
      return null;
    }
    const amount = wordUint2(lower.slice(74, 138));
    if (amount >= APPROVAL_CAP2) {
      return null;
    }
    return { spender, amount };
  }
  function decodeV3Fill(dataHex) {
    if (typeof dataHex !== "string" || !/^0x(?:[0-9a-fA-F]{2})+$/.test(dataHex)) {
      return null;
    }
    const h = dataHex.toLowerCase().slice(2);
    if (h.slice(0, 8) !== MULTICALL_SELECTOR) {
      return null;
    }
    const body = h.slice(8);
    const word = (i) => body.slice(i * 64, (i + 1) * 64);
    if (body.length < 3 * 64 || wordUint2(word(0)) === 0n || wordUint2(word(1)) !== 64n) {
      return null;
    }
    const n = Number(wordUint2(word(2)));
    if (n < 1 || n > 2) {
      return null;
    }
    const base = 3 * 64;
    let cursor = n * 64;
    const elems = [];
    for (let i = 0; i < n; i++) {
      const off = wordUint2(body.slice(base + i * 64, base + (i + 1) * 64));
      if (off !== BigInt(cursor / 2)) {
        return null;
      }
      const len = Number(wordUint2(body.slice(base + cursor, base + cursor + 64)));
      const start = base + cursor + 64;
      const end = start + len * 2;
      const padded = start + Math.ceil(len / 32) * 64;
      if (body.length < padded || !/^0*$/.test(body.slice(end, padded))) {
        return null;
      }
      elems.push(body.slice(start, end));
      cursor = padded - base;
    }
    if (body.length !== base + cursor) {
      return null;
    }
    const s = elems[0];
    if (s === void 0 || s.length !== 8 + 7 * 64 || s.slice(0, 8) !== EXACT_INPUT_SINGLE_SELECTOR) {
      return null;
    }
    const sw = (i) => s.slice(8 + i * 64, 8 + (i + 1) * 64);
    const tokenIn = wordAddress(sw(0));
    const tokenOut = wordAddress(sw(1));
    let recipient = wordAddress(sw(3));
    const amountIn = wordUint2(sw(4));
    const minOut = wordUint2(sw(5));
    if (!tokenIn || !tokenOut || !recipient || tokenIn === tokenOut || amountIn === 0n || minOut === 0n) {
      return null;
    }
    let refundETH = false;
    let unwrap = false;
    if (n === 2) {
      const t = elems[1];
      if (t === void 0) {
        return null;
      }
      if (t === REFUND_ETH_SELECTOR) {
        refundETH = true;
      } else if (t.length === 8 + 2 * 64 && t.slice(0, 8) === UNWRAP_WETH9_SELECTOR) {
        const to = wordAddress(t.slice(8 + 64));
        if (!to || recipient !== ROUTER_SELF || wordUint2(t.slice(8, 72)) !== minOut) {
          return null;
        }
        unwrap = true;
        recipient = to;
      } else {
        return null;
      }
    }
    if (recipient === ZERO_ADDRESS4 || recipient === ROUTER_SELF) {
      return null;
    }
    return { tokenIn, tokenOut, recipient, amountIn, minOut, refundETH, unwrap };
  }
  var TRADE_ROUTER = "0x3bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e";
  function isValidDecimals(decimals) {
    return typeof decimals === "number" && Number.isInteger(decimals) && decimals >= 0 && decimals <= 36;
  }
  function verifyTradeCall(fromNorm, toNorm, call) {
    const summary = call.summary;
    const token = normalizeAddress2(summary.token);
    const spender = normalizeAddress2(summary.spender);
    const amount = parseDecimalUint2562(summary.amount);
    const valueWei = parseHexUint2562(call.valueHex);
    if (!token || !spender || spender !== TRADE_ROUTER || spender === fromNorm || amount === null || amount <= 0n || valueWei === null) {
      return false;
    }
    if (summary.kind === "approve") {
      const d = decodeApprove2(call.dataHex);
      return summary.asset.toUpperCase() !== "ETH" && isValidDecimals(summary.decimals) && toNorm === token && valueWei === 0n && d !== null && d.spender === spender && d.amount === amount;
    }
    const recipient = normalizeAddress2(summary.recipient);
    const tokenOut = normalizeAddress2(summary.tokenOut);
    const minOut = parseDecimalUint2562(summary.minOut);
    const assetOut = (summary.assetOut ?? "").toUpperCase();
    const ethIn = summary.asset.toUpperCase() === "ETH";
    const ethOut = assetOut === "ETH";
    const f = decodeV3Fill(call.dataHex);
    return f !== null && recipient === fromNorm && toNorm === spender && !!tokenOut && minOut !== null && !(ethIn && ethOut) && f.tokenIn === token && f.tokenOut === tokenOut && f.recipient === fromNorm && f.amountIn === amount && f.minOut === minOut && f.refundETH === ethIn && f.unwrap === ethOut && valueWei === (ethIn ? amount : 0n);
  }
  var payloadFailureCheck = "";
  function failPayloadCheck(kind, check) {
    payloadFailureCheck = `${kind}_${check}`;
    console.error(`Wallet payload check failed: ${payloadFailureCheck}`);
    return false;
  }
  function payloadMismatchErrorCode() {
    return payloadFailureCheck ? `payload_mismatch_${payloadFailureCheck}` : "payload_summary_mismatch";
  }
  function verifyV3Liquidity(call, owner, chain) {
    const summary = call.summary;
    const nfpm = "0x1238536071e1c677a632429e3655c799b22cda52";
    const usdc = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
    const weth = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
    const target = normalizeAddress2(call.to);
    if (chain !== 11155111 || parseHexUint2562(call.valueHex) !== 0n || call.dataHex.toLowerCase() !== summary.lpData || !/^0x[0-9a-f]+$/i.test(call.dataHex)) return false;
    const data = call.dataHex.toLowerCase().slice(2);
    const word = (i) => data.slice(8 + i * 64, 8 + (i + 1) * 64);
    const number = (i) => wordUint2(word(i));
    const shape = (selector, words) => data.startsWith(selector) && data.length === 8 + words * 64;
    const address = (value) => "0".repeat(24) + value.slice(2);
    const now = BigInt(Math.floor(Date.now() / 1e3));
    const deadline = (value) => value > now && value <= now + 600n;
    const collect = (d) => d.length === 264 && d.startsWith("fc6f7865") && wordUint2(d.slice(8, 72)) > 0n && d.slice(72, 136) === address(owner) && d.slice(136) === ("0".repeat(32) + "f".repeat(32)).repeat(2);
    if (summary.kind === "lp_approve") {
      const amount = parseDecimalUint2562(summary.amount);
      const tokenOK = target === usdc && summary.asset === "USDC" && summary.decimals === 6 || target === weth && summary.asset === "WETH" && summary.decimals === 18;
      return tokenOK && shape("095ea7b3", 2) && word(0) === address(nfpm) && amount !== null && amount > 0n && amount < APPROVAL_CAP2 && number(1) === amount;
    }
    if (target !== nfpm || normalizeAddress2(summary.recipient) !== owner) return false;
    switch (summary.kind) {
      case "lp_mint": {
        if (!shape("88316456", 11)) return false;
        const spacing = (/* @__PURE__ */ new Map([[100n, 1n], [500n, 10n], [3000n, 60n], [10000n, 200n]])).get(number(2));
        const lo = BigInt.asIntN(256, number(3)), hi = BigInt.asIntN(256, number(4));
        return word(0) === address(usdc) && word(1) === address(weth) && spacing !== void 0 && lo >= -887272n && hi <= 887272n && lo < hi && lo % spacing === 0n && hi % spacing === 0n && (number(7) > 0n || number(8) > 0n) && number(7) <= number(5) && number(8) <= number(6) && word(9) === address(owner) && deadline(number(10));
      }
      case "lp_increase": {
        const summaryID = parseDecimalUint2562(summary.amount);
        return shape("219f5d17", 6) && summaryID !== null && number(0) > 0n && number(0) === summaryID && (number(3) > 0n || number(4) > 0n) && number(3) <= number(1) && number(4) <= number(2) && deadline(number(5));
      }
      case "lp_collect": {
        const summaryID = parseDecimalUint2562(summary.amount);
        return collect(data) && summaryID !== null && number(0) === summaryID;
      }
      case "lp_burn": {
        const summaryID = parseDecimalUint2562(summary.amount);
        return shape("42966c68", 1) && summaryID !== null && number(0) > 0n && number(0) === summaryID;
      }
      case "lp_decrease": {
        const summaryID = parseDecimalUint2562(summary.amount);
        if (summaryID === null || !shape("ac9650d8", 17) || number(0) !== 32n || number(1) !== 2n || number(2) !== 64n || number(3) !== 288n || number(4) !== 164n || number(11) !== 132n) return false;
        const d = data.slice(328, 656), c = data.slice(776, 1040);
        const liquidity = wordUint2(d.slice(72, 136));
        return d.startsWith("0c49ccbe") && wordUint2(d.slice(8, 72)) === summaryID && d.slice(8, 72) === c.slice(8, 72) && liquidity > 0n && liquidity < 1n << 128n && /[1-9a-f]/.test(d.slice(136, 264)) && deadline(wordUint2(d.slice(264, 328))) && collect(c) && /^0+$/.test(data.slice(656, 712)) && /^0+$/.test(data.slice(1040));
      }
      default:
        return false;
    }
  }
  function verifyCallAgainstSummary(fromHex, call, chain) {
    payloadFailureCheck = "";
    const fromNorm = normalizeAddress2(fromHex);
    const toNorm = normalizeAddress2(call.to);
    const summary = call.summary;
    if (!fromNorm || !toNorm || fromNorm === ZERO_ADDRESS4 || toNorm === ZERO_ADDRESS4 || !summary) {
      return false;
    }
    if (summary.kind.startsWith("lp_")) return verifyV3Liquidity(call, fromNorm, chain);
    if (summary.kind.startsWith("morpho_")) return verifyMorpho(call, fromNorm, chain);
    if (summary.kind === "weth_wrap") {
      const weth = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
      const expected = parseDecimalUint2562(summary.amount);
      const valueWei2 = parseHexUint2562(call.valueHex);
      const ok = toNorm === weth && chain === 11155111 && expected !== null && valueWei2 === expected && call.dataHex.toLowerCase() === "0xd0e30db0" && summary.asset === "WETH";
      return ok ? true : failPayloadCheck("weth_wrap", "call");
    }
    if (summary.kind === "upgrade") {
      const ok = toNorm === fromNorm && normalizeAddress2(summary.recipient) === fromNorm && parseHexUint2562(call.valueHex) === 0n && (call.dataHex === "" || call.dataHex === "0x") && summary.amount === "0";
      return ok ? true : failPayloadCheck("upgrade", "call");
    }
    if (summary.kind === "gmx_cancel") {
      const h = call.dataHex.toLowerCase().slice(2);
      const checks = {
        target_chain: chain === 421614,
        exchange_router: toNorm === "0x3fb6d5429612588510341ea60aacc282db264295",
        zero_value: call.valueHex === "0x0",
        calldata_length: h.length === 72,
        selector: h.slice(0, 8) === "7489ec23",
        order_key: summary.amount === h.slice(8),
        recipient: normalizeAddress2(summary.recipient) === fromNorm
      };
      const failed = Object.entries(checks).find(([, ok]) => !ok);
      return failed ? failPayloadCheck("gmx_cancel", failed[0]) : true;
    }
    if (summary.kind === "gmx_order") {
      const h = call.dataHex.toLowerCase().slice(2), value = parseHexUint2562(call.valueHex), amount = parseDecimalUint2562(summary.amount), size = parseDecimalUint2562(summary.sizeUsd), trigger = parseDecimalUint2562(summary.trigger), acceptable = parseDecimalUint2562(summary.acceptable), fee = parseDecimalUint2562(summary.executionFee);
      const headerChecks = {
        target_chain: chain === 421614,
        exchange_router: toNorm === "0x3fb6d5429612588510341ea60aacc282db264295",
        multicall_selector: h.slice(0, 8) === "ac9650d8",
        transaction_value: value !== null,
        summary_collateral: amount !== null,
        summary_size: size !== null,
        summary_trigger: trigger !== null,
        summary_acceptable_price: acceptable !== null,
        summary_execution_fee: fee !== null
      };
      const failedHeader = Object.entries(headerChecks).find(([, ok]) => !ok);
      if (failedHeader) return failPayloadCheck("gmx_order", failedHeader[0]);
      if (value === null || amount === null || size === null || trigger === null || acceptable === null || fee === null) return false;
      const body = h.slice(8), word = (s, o) => s.slice(o * 2, (o + 32) * 2), uint = (s, o) => wordUint2(word(s, o));
      const root = Number(uint(body, 0)), n = Number(uint(body, root));
      if (n !== 2) return failPayloadCheck("gmx_order", "multicall_length");
      const base = root + 32, parts = [];
      for (let i = 0; i < 2; i++) {
        const off = Number(uint(body, root + 32 + i * 32)), start = base + off, len = Number(uint(body, start));
        parts.push(body.slice((start + 32) * 2, (start + 32 + len) * 2));
      }
      const send = parts[0], create = parts[1];
      if (!send) return failPayloadCheck("gmx_order", "send_wnt_missing");
      if (!create) return failPayloadCheck("gmx_order", "create_order_missing");
      const callChecks = {
        send_wnt_length: send.length === 136,
        send_wnt_selector: send.slice(0, 8) === "7d39aaf1",
        order_vault: wordAddress(send.slice(8, 72)) === "0x1b8ac606de71686fd2a1aedecb6e0efba28909a2",
        send_wnt_amount: wordUint2(send.slice(72, 136)) === value,
        create_order_selector: create.slice(0, 8) === "f59c48eb"
      };
      const failedCall = Object.entries(callChecks).find(([, ok]) => !ok);
      if (failedCall) return failPayloadCheck("gmx_order", failedCall[0]);
      const a = create.slice(8), tuple = Number(uint(a, 0)), addrOff = Number(uint(a, tuple)), addrBase = tuple + addrOff, addr = (i) => wordAddress(word(a, addrBase + i * 32));
      const kind = Number(uint(a, tuple + 9 * 32)), isLong = uint(a, tuple + 11 * 32) === 1n, unwrap = uint(a, tuple + 12 * 32) === 1n;
      const checks = { receiver: addr(0) === fromNorm, cancellation_receiver: addr(1) === fromNorm, callback_contract: addr(2) === ZERO_ADDRESS4, ui_fee_receiver: addr(3) === ZERO_ADDRESS4, market: addr(4) === normalizeAddress2(summary.market), collateral_token: addr(5) === "0x980b62da83eff3d4576c647993b0c1d7faf17c73", swap_path_offset: uint(a, addrBase + 6 * 32) === 224n, swap_path_length: uint(a, addrBase + 224) === 0n, size_delta_usd: uint(a, tuple + 32) === size, collateral_amount: uint(a, tuple + 64) === amount, trigger_price: uint(a, tuple + 96) === trigger, acceptable_price: uint(a, tuple + 128) === acceptable, execution_fee: uint(a, tuple + 160) === fee, callback_gas_limit: uint(a, tuple + 192) === 0n, min_output_amount: uint(a, tuple + 224) === 0n, valid_from_time: uint(a, tuple + 256) === 0n, order_type: kind === (summary.orderType ?? -1), decrease_swap_type: uint(a, tuple + 10 * 32) === 0n, is_long: isLong === (summary.side === "long"), unwrap_native: unwrap === (kind !== 2), auto_cancel: uint(a, tuple + 13 * 32) === 0n, referral_code: uint(a, tuple + 14 * 32) === 0n, data_list: uint(a, tuple + Number(uint(a, tuple + 15 * 32))) === 0n, total_value: value === amount + fee };
      const failed = Object.entries(checks).find(([, ok]) => !ok);
      return failed ? failPayloadCheck("gmx_order", failed[0]) : true;
    }
    if (summary.kind === "cctp_approve") {
      const d = decodeApprove2(call.dataHex), amount = parseDecimalUint2562(summary.amount);
      return chain === 11155111 && toNorm === "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238" && call.valueHex === "0x0" && d !== null && amount !== null && amount > 0n && d.spender === "0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa" && d.amount === amount && summary.asset === "USDC" && summary.decimals === 6 && normalizeAddress2(summary.token) === toNorm && normalizeAddress2(summary.spender) === d.spender && normalizeAddress2(summary.recipient) === fromNorm;
    }
    if (summary.kind === "cctp_burn") {
      const h = call.dataHex.toLowerCase().slice(2), amount = parseDecimalUint2562(summary.amount), maxFee = parseDecimalUint2562(summary.maxFee);
      if (chain !== 11155111 || toNorm !== "0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa" || call.valueHex !== "0x0" || h.length !== 8 + 10 * 64 || h.slice(0, 8) !== "779b432d" || amount === null || maxFee === null) return false;
      const w = (i) => h.slice(8 + i * 64, 8 + (i + 1) * 64), u = (i) => wordUint2(w(i));
      return u(0) === amount && u(1) === BigInt(summary.domain ?? 0) && wordAddress(w(2)) === fromNorm && wordAddress(w(3)) === "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238" && u(4) === 0n && u(5) === maxFee && u(6) === BigInt(summary.finality ?? 0) && u(7) === 256n && u(8) === 32n && w(9) === "636374702d666f72776172640000000000000000000000000000000000000000" && [2, 3, 6].includes(summary.domain ?? 0) && [1e3, 2e3].includes(summary.finality ?? 0) && maxFee < amount && summary.asset === "USDC" && summary.decimals === 6 && normalizeAddress2(summary.recipient) === fromNorm;
    }
    if (summary.kind === "bridge_deposit") {
      const bridges = {
        "Base Sepolia": "0xfd0bf71f60660e2f608ed56e1659c450eb113120",
        "OP Sepolia": "0xfbb0621e0b23b5478b630bd55a5f21f67730b0f1",
        "Arbitrum Sepolia": "0xaae29b0366299461418f5324a79afc425be5ae21"
      };
      const amount = parseDecimalUint2562(summary.amount);
      const value = parseHexUint2562(call.valueHex);
      const ownerWord = fromNorm.slice(2).padStart(64, "0");
      const input = call.dataHex.toLowerCase();
      if (summary.destination === "Arbitrum Sepolia") {
        const h = input.slice(2);
        if (chain !== 11155111 || toNorm !== bridges["Arbitrum Sepolia"] || h.length !== 8 + 9 * 64 || h.slice(0, 8) !== "6e6e8a6a" || amount === null || value === null) return false;
        const w = (i) => h.slice(8 + i * 64, 8 + (i + 1) * 64), same = (i) => wordAddress(w(i)) === fromNorm;
        const l2 = wordUint2(w(1)), submission = wordUint2(w(2)), gas = wordUint2(w(5)), gasPrice = wordUint2(w(6));
        return same(0) && same(3) && same(4) && l2 === amount && submission > 0n && gas === 100000n && gasPrice > 0n && gasPrice <= 1000000000n && wordUint2(w(7)) === 256n && wordUint2(w(8)) === 0n && value === amount + submission + gas * gasPrice && summary.asset === "ETH" && summary.decimals === 18 && normalizeAddress2(summary.recipient) === fromNorm;
      }
      const expected = "0x9a2ac6d5" + ownerWord + 200000n.toString(16).padStart(64, "0") + 96n.toString(16).padStart(64, "0") + "0".repeat(64);
      return chain === 11155111 && bridges[summary.destination ?? ""] === toNorm && amount !== null && amount > 0n && value === amount && summary.asset === "ETH" && summary.decimals === 18 && normalizeAddress2(summary.recipient) === fromNorm && input === expected;
    }
    if (summary.kind === "flash_deploy") {
      const input = call.dataHex.toLowerCase();
      const ownerWord = fromNorm.slice(2).padStart(64, "0");
      return (chain === 11155111 || chain === 31337) && toNorm === "0x4e59b44847b379578588920ca78fbf26c0b4956c" && call.valueHex === "0x0" && summary.asset === "FLASH" && summary.amount === "0" && normalizeAddress2(summary.recipient) === fromNorm && normalizeAddress2(summary.receiver) !== null && input.length === 2 + 64 + FLASH_INIT_HEX_LENGTH + 64 && input.slice(2, 66) === ownerWord && input.slice(-64) === ownerWord;
    }
    if (summary.kind === "flash_arb") {
      const h = call.dataHex.toLowerCase().slice(2);
      if (chain !== 11155111 && chain !== 31337 || call.valueHex !== "0x0" || h.length !== 8 + 9 * 64 || h.slice(0, 8) !== "0ba90a59" || normalizeAddress2(summary.receiver) !== toNorm || normalizeAddress2(summary.recipient) !== fromNorm) return false;
      const w = (i) => h.slice(8 + i * 64, 8 + (i + 1) * 64), u = (i) => wordUint2(w(i));
      const addr = wordAddress(w(2)), source = u(0), loan = Number(u(1)), buy = Number(u(4)), sell = Number(u(5));
      const fees = [100, 500, 3e3, 1e4], amount = u(3), minMid = u(6), minProfit = u(7);
      const token = normalizeAddress2(summary.token), usdc = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238", weth = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
      return source === 1n && addr !== null && (addr === usdc || addr === weth) && token === addr && amount > 0n && minMid > 0n && minProfit > 0n && fees.includes(buy) && fees.includes(sell) && buy !== sell && fees.includes(loan) && loan !== buy && loan !== sell && summary.source === "uniswap" && summary.loanFee === loan && summary.buyFee === buy && summary.sellFee === sell && summary.amount === amount.toString() && summary.minProfit === minProfit.toString() && summary.asset === (addr === usdc ? "USDC" : "WETH") && summary.decimals === (addr === usdc ? 6 : 18);
    }
    if (summary.kind.startsWith("stake_")) {
      const steth = "0x3e3fe7dbc6b4c189e7128855dd526361c49b40af";
      const wsteth = "0xb82381a3fbd3fafa77b3a7be693342618240067b";
      const amount = parseDecimalUint2562(summary.amount);
      const value = parseHexUint2562(call.valueHex);
      if (chain !== 11155111 || amount === null || amount <= 0n || value === null || summary.decimals !== 18 || normalizeAddress2(summary.token) !== steth || normalizeAddress2(summary.spender) !== wsteth || normalizeAddress2(summary.recipient) !== fromNorm) return false;
      const units = amount.toString(16).padStart(64, "0");
      const input = (call.dataHex ?? "").toLowerCase();
      switch (summary.kind) {
        case "stake_submit":
          return toNorm === steth && summary.asset === "ETH" && value === amount && input === "0xa1903eab" + "0".repeat(64);
        case "stake_approve":
          return toNorm === steth && summary.asset === "stETH" && value === 0n && amount < APPROVAL_CAP2 && input === "0x095ea7b3" + wsteth.slice(2).padStart(64, "0") + units;
        case "stake_wrap":
          return toNorm === wsteth && summary.asset === "stETH" && value === 0n && input === "0xea598cb0" + units;
        case "stake_unwrap":
          return toNorm === wsteth && summary.asset === "wstETH" && value === 0n && input === "0xde0e9a3e" + units;
        default:
          return false;
      }
    }
    if (summary.kind.startsWith("lend_")) {
      const pool = "0x6ae43d3271ff6888e7fc43fd7321a503ff738951";
      const reserves = {
        USDC: { token: "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8", decimals: 6 },
        WETH: { token: "0xc558dbdd856501fcd9aaf1e62eae57a9f0629a3c", decimals: 18 },
        LINK: { token: "0xf8fb3713d459d7c1018bd0a49d19b4c44290ebe5", decimals: 18 }
      };
      const reserve = Object.prototype.hasOwnProperty.call(reserves, summary.asset) ? reserves[summary.asset] : void 0;
      if (reserve === void 0) return false;
      const token = reserve.token;
      const amount = parseDecimalUint2562(summary.amount);
      if (chain !== 11155111 || amount === null || amount <= 0n || amount === (1n << 256n) - 1n || summary.decimals !== reserve.decimals || normalizeAddress2(summary.token) !== token || normalizeAddress2(summary.recipient) !== fromNorm || normalizeAddress2(summary.spender) !== pool || call.valueHex !== "0x0") return false;
      const word = (a) => a.slice(2).padStart(64, "0");
      const units = amount.toString(16).padStart(64, "0");
      const fields = word(token) + units + word(fromNorm);
      const input = call.dataHex.toLowerCase();
      if (summary.kind === "lend_approve") return toNorm === token && amount < APPROVAL_CAP2 && input === "0x095ea7b3" + word(pool) + units;
      if (summary.kind === "lend_supply") return toNorm === pool && input === "0x617ba037" + fields + "0".repeat(64);
      return summary.kind === "lend_withdraw" && toNorm === pool && input === "0x69328dec" + fields;
    }
    if (summary.kind === "trade" || summary.kind === "approve" && summary.spender) {
      return verifyTradeCall(fromNorm, toNorm, call);
    }
    const recipientNorm = normalizeAddress2(summary.recipient);
    const expectedAmount = parseDecimalUint2562(summary.amount);
    const valueWei = parseHexUint2562(call.valueHex);
    if (!recipientNorm || recipientNorm === ZERO_ADDRESS4 || recipientNorm === fromNorm || expectedAmount === null || expectedAmount <= 0n || valueWei === null) {
      return false;
    }
    if (summary.kind === "eth") {
      if (summary.asset.toUpperCase() !== "ETH" || summary.token || summary.decimals !== 18) {
        return false;
      }
      const dataNorm = (call.dataHex ?? "").toLowerCase();
      if (dataNorm !== "" && dataNorm !== "0x") {
        return false;
      }
      return toNorm === recipientNorm && valueWei === expectedAmount;
    }
    if (summary.kind === "erc20") {
      const tokenNorm = normalizeAddress2(summary.token);
      if (!tokenNorm || tokenNorm === ZERO_ADDRESS4 || tokenNorm === recipientNorm || summary.asset.toUpperCase() === "ETH" || !isValidDecimals(summary.decimals)) {
        return false;
      }
      if (toNorm !== tokenNorm || valueWei !== 0n) {
        return false;
      }
      const decoded = decodeERC20Transfer(call.dataHex);
      if (!decoded) {
        return false;
      }
      return decoded.recipient === recipientNorm && decoded.amount === expectedAmount;
    }
    if (summary.kind === "swap") {
      const tokenNorm = normalizeAddress2(summary.token);
      const data = (call.dataHex ?? "").toLowerCase();
      if (chain !== 11155111 || summary.asset.toUpperCase() !== "ETH" || summary.decimals !== 18 || !tokenNorm || tokenNorm === ZERO_ADDRESS4 || tokenNorm === recipientNorm || tokenNorm === SEPOLIA_WETH || recipientNorm !== V2_ROUTER || toNorm !== V2_ROUTER || valueWei !== expectedAmount || !/^0x[0-9a-f]{456}$/.test(data) || data.slice(0, 10) !== "0x7ff36ab5") {
        return false;
      }
      const w = (i) => data.slice(10 + i * 64, 10 + (i + 1) * 64);
      return wordUint2(w(0)) > 0n && wordUint2(w(1)) === 128n && wordAddress(w(2)) === fromNorm && w(3).slice(0, 48) === "0".repeat(48) && wordUint2(w(3)) > 0n && wordUint2(w(4)) === 2n && wordAddress(w(5)) === SEPOLIA_WETH && wordAddress(w(6)) === tokenNorm;
    }
    if (summary.kind === "approve" || summary.kind === "sell") {
      const tokenNorm = normalizeAddress2(summary.token);
      if (chain !== 11155111 || !tokenNorm || tokenNorm === ZERO_ADDRESS4 || tokenNorm === recipientNorm || tokenNorm === SEPOLIA_WETH || recipientNorm !== V2_ROUTER || summary.asset.toUpperCase() === "ETH" || !isValidDecimals(summary.decimals) || valueWei !== 0n) {
        return false;
      }
      const data = (call.dataHex ?? "").toLowerCase();
      if (summary.kind === "approve") {
        if (toNorm !== tokenNorm || expectedAmount >= APPROVAL_CAP2 || !/^0x[0-9a-f]{136}$/.test(data) || data.slice(0, 10) !== ERC20_APPROVE_SELECTOR || data.slice(10, 34) !== "000000000000000000000000") {
          return false;
        }
        return "0x" + data.slice(34, 74) === recipientNorm && BigInt("0x" + data.slice(74, 138)) === expectedAmount;
      }
      if (toNorm !== recipientNorm || !/^0x[0-9a-f]{520}$/.test(data) || data.slice(0, 10) !== V2_SELL_FOR_ETH_SELECTOR) {
        return false;
      }
      const w = (i) => data.slice(10 + i * 64, 10 + (i + 1) * 64);
      return wordUint2(w(0)) === expectedAmount && wordUint2(w(1)) > 0n && wordUint2(w(2)) === 160n && wordAddress(w(3)) === fromNorm && w(4).slice(0, 48) === "0".repeat(48) && wordUint2(w(4)) > 0n && wordUint2(w(5)) === 2n && wordAddress(w(6)) === tokenNorm && wordAddress(w(7)) === SEPOLIA_WETH;
    }
    return false;
  }
  function formatTokenUnits(base, decimals) {
    if (decimals <= 0 || decimals > 36) {
      return base.toString();
    }
    const padded = base.toString().padStart(decimals + 1, "0");
    const whole = padded.slice(0, padded.length - decimals);
    const frac = padded.slice(padded.length - decimals).replace(/0+$/, "");
    return frac.length > 0 ? `${whole}.${frac}` : whole;
  }
  function feePercent(fee) {
    return `${Number((fee / 1e4).toFixed(2))}%`;
  }
  function describeTransferSummary(fromHex, call, targetChainName, chain) {
    const summary = call.summary;
    if (!summary || summary.kind !== "eth" && summary.kind !== "erc20") {
      return null;
    }
    if (!verifyCallAgainstSummary(fromHex, call, chain)) {
      return null;
    }
    const amountBase = parseDecimalUint2562(summary.amount);
    if (amountBase === null || !isValidDecimals(summary.decimals)) {
      return null;
    }
    const formatted = formatTokenUnits(amountBase, summary.decimals);
    return `Requested action: Sign ${formatted} ${summary.asset} transfer to ${summary.recipient} on ${targetChainName ?? "configured chain"}`;
  }
  function describeSignTx(fromHex, call, chain) {
    const summary = call.summary;
    const signer = normalizeAddress2(fromHex);
    if (!summary || !signer || !verifyCallAgainstSummary(fromHex, call, chain)) {
      return null;
    }
    const h = (call.dataHex ?? "").toLowerCase().slice(2);
    const word = (i) => h.slice(8 + i * 64, 8 + (i + 1) * 64);
    switch (summary.kind) {
      case "flash_deploy": {
        const receiver = normalizeAddress2(summary.receiver ?? "");
        if (!receiver || receiver === ZERO_ADDRESS4) {
          return null;
        }
        return `Deploy your flash-loan receiver at ${receiver} (${chain === 31337 ? "local Anvil" : "Ethereum Sepolia"}).`;
      }
      case "flash_arb": {
        const source = Number(wordUint2(word(0)));
        const loanFee = Number(wordUint2(word(1)));
        const token = wordAddress(word(2)) === "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238" ? "USDC" : "WETH";
        const decimals = token === "USDC" ? 6 : 18;
        const amount = formatTokenUnits(wordUint2(word(3)), decimals);
        const buy = feePercent(Number(wordUint2(word(4))));
        const sell = feePercent(Number(wordUint2(word(5))));
        const minProfit = formatTokenUnits(wordUint2(word(7)), decimals);
        const lender = source === 0 ? "Balancer" : `Uniswap ${feePercent(loanFee)} pool`;
        return `Flash arbitrage: borrow ${amount} ${token} from ${lender}, buy on ${buy} pool, sell on ${sell} pool; minimum profit ${minProfit} ${token} to ${signer}.`;
      }
      case "bridge_deposit": {
        const amountBase = parseDecimalUint2562(summary.amount);
        if (amountBase === null) {
          return null;
        }
        const destination = summary.destination ?? "";
        let text = `Bridge ${formatTokenUnits(amountBase, 18)} ETH from Ethereum Sepolia to ${destination}, to your same address ${signer}.`;
        if (destination === "Arbitrum Sepolia") {
          const value = parseHexUint2562(call.valueHex);
          if (value === null || value < amountBase) {
            return null;
          }
          text += ` Includes up to ${formatTokenUnits(value - amountBase, 18)} ETH for Arbitrum fees, refunded to ${signer}.`;
        }
        return text;
      }
      case "lp_approve":
        return `Approve ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} for the Uniswap V3 position manager.`;
      case "lp_mint":
        return "Mint a Uniswap V3 WETH/USDC position to your wallet.";
      case "lp_increase":
        return `Add liquidity to Uniswap V3 position #${summary.amount}.`;
      case "lp_decrease":
        return `Remove liquidity from Uniswap V3 position #${summary.amount} and collect to your wallet.`;
      case "lp_collect":
        return `Collect owed tokens from Uniswap V3 position #${summary.amount} to your wallet.`;
      case "lp_burn":
        return `Close empty Uniswap V3 position #${summary.amount}.`;
      case "morpho_approve":
        return `Approve exactly ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} for Morpho.`;
      case "morpho_vault_deposit":
        return `Deposit ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} into a Morpho vault, shares to your wallet.`;
      case "morpho_vault_withdraw":
        return `Withdraw ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} from a Morpho vault to your wallet.`;
      case "morpho_vault_redeem":
        return `Withdraw everything from a Morpho vault to your wallet.`;
      case "morpho_supply":
        return `Lend ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} in a Morpho market, credited to your wallet.`;
      case "morpho_withdraw":
        return `Withdraw your lent ${summary.asset} from a Morpho market to your wallet.`;
      case "morpho_collateral_supply":
        return `Add ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} collateral to your Morpho position.`;
      case "morpho_collateral_withdraw":
        return `Take ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} collateral back from Morpho to your wallet.`;
      case "morpho_borrow":
        return `Borrow ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} from Morpho to your wallet.`;
      case "morpho_repay":
        return `Repay ${summary.asset} debt on your Morpho position.`;
      case "morpho_market_create":
        return "Create a Morpho Blue market (WETH collateral, the Chainlink ETH / USD oracle).";
      case "morpho_liquidate":
        return `Liquidate an unhealthy Morpho position: repay its ${summary.asset} debt and receive its WETH collateral.`;
      case "morpho_vault_create":
        return `Create your own Morpho vault for ${summary.asset}, owned by your wallet.`;
      case "morpho_approve_vault":
        return `Approve exactly ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} for your own Morpho vault (not on the pinned list).`;
      case "morpho_myvault_deposit":
        return `Deposit ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} into your own Morpho vault, shares to your wallet.`;
      case "morpho_myvault_withdraw":
        return `Withdraw ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} from your own Morpho vault to your wallet.`;
      case "morpho_myvault_redeem":
        return "Withdraw everything from your own Morpho vault to your wallet.";
      case "morpho_vault_cap":
        return "Set a market's supply cap on your Morpho vault.";
      case "morpho_vault_accept_cap":
        return "Accept a pending supply cap on your Morpho vault.";
      case "morpho_vault_queue":
        return "Set the supply queue of your Morpho vault.";
      case "morpho_vault_reallocate":
        return "Move your Morpho vault's money between markets.";
      case "morpho_vault_fee_recipient":
        return "Make your wallet the fee recipient of your Morpho vault.";
      case "morpho_vault_fee":
        return "Set the performance fee of your Morpho vault (at most 50%).";
      case "morpho_vault_name":
        return "Rename your Morpho vault.";
      case "morpho_vault_symbol":
        return "Change the symbol of your Morpho vault.";
      case "weth_wrap":
        return `Wrap ${summary.amount} base units of ETH into WETH9.`;
      case "gmx_order": {
        const body = h.slice(8);
        const wordAt = (s, o) => s.slice(o * 2, (o + 32) * 2);
        const uintAt = (s, o) => wordUint2(wordAt(s, o));
        const root = Number(uintAt(body, 0));
        const n = Number(uintAt(body, root));
        if (n !== 2) {
          return null;
        }
        const base = root + 32;
        const parts = [];
        for (let i = 0; i < 2; i++) {
          const off = Number(uintAt(body, root + 32 + i * 32));
          const start = base + off;
          const len = Number(uintAt(body, start));
          parts.push(body.slice((start + 32) * 2, (start + 32 + len) * 2));
        }
        const create = parts[1];
        if (!create) {
          return null;
        }
        const a = create.slice(8);
        const tuple = Number(uintAt(a, 0));
        const addrBase = tuple + Number(uintAt(a, tuple));
        const market = wordAddress(wordAt(a, addrBase + 4 * 32));
        const indexDecimals = market === "0xb6fc4c9eb02c35a134044526c62bb15014ac0bcc" ? 18 : market === "0x3a83246bddd60c4e71c91c10d9a66fd64399bbcf" ? 8 : -1;
        if (indexDecimals < 0) {
          return null;
        }
        const kind = Number(uintAt(a, tuple + 9 * 32));
        const isLong = uintAt(a, tuple + 11 * 32) === 1n;
        const sizeUsd = formatTokenUnits(uintAt(a, tuple + 32), 30);
        const collateral = formatTokenUnits(uintAt(a, tuple + 64), 18);
        const acceptable = formatTokenUnits(uintAt(a, tuple + 128), 30 - indexDecimals);
        const fee = formatTokenUnits(uintAt(a, tuple + 160), 18);
        const side = isLong ? "long" : "short";
        const verb = kind === 2 ? "Open a" : "Reduce a";
        return `${verb} ${side} GMX position with ${collateral} ETH collateral, size ${sizeUsd} USD, acceptable price ${acceptable} USD, execution fee ${fee} ETH on Arbitrum Sepolia.`;
      }
      case "gmx_cancel": {
        return `Cancel the pending GMX order 0x${h.slice(8, 72)} on Arbitrum Sepolia.`;
      }
      case "cctp_approve": {
        const amount = parseDecimalUint2562(summary.amount);
        if (amount === null) {
          return null;
        }
        return `Approve exactly ${formatTokenUnits(amount, 6)} USDC for Circle's TokenMessengerV2.`;
      }
      case "cctp_burn": {
        const domain = Number(wordUint2(word(1)));
        const destination = domain === 6 ? "Base Sepolia" : domain === 2 ? "OP Sepolia" : domain === 3 ? "Arbitrum Sepolia" : "";
        if (!destination) {
          return null;
        }
        return `Send ${formatTokenUnits(wordUint2(word(0)), 6)} USDC to ${destination} by Circle CCTP; Circle mints it to ${signer} and keeps up to ${formatTokenUnits(wordUint2(word(5)), 6)} USDC.`;
      }
      case "eth": {
        const amount = parseDecimalUint2562(summary.amount);
        return amount === null ? null : `Send ${formatTokenUnits(amount, 18)} ETH to ${normalizeAddress2(summary.recipient)}.`;
      }
      case "erc20": {
        const amount = parseDecimalUint2562(summary.amount);
        return amount === null ? null : `Send ${formatTokenUnits(amount, summary.decimals)} ${summary.asset.toUpperCase()} to ${normalizeAddress2(summary.recipient)}.`;
      }
      case "approve": {
        const amount = parseDecimalUint2562(summary.amount);
        return amount === null ? null : `Approve ${formatTokenUnits(amount, summary.decimals)} ${summary.asset.toUpperCase()} for ${normalizeAddress2(summary.spender ?? "")}.`;
      }
      default:
        return null;
    }
  }
  function localTestNetworkURL(session) {
    const url = session.localRpcUrl;
    if (session.targetChainId !== 31337 || typeof url !== "string") {
      return "";
    }
    const match = /^http:\/\/127\.0\.0\.1:([1-9][0-9]{3,4})$/.exec(url);
    const port = match ? Number(match[1]) : 0;
    return port >= 1024 && port <= 65535 ? url : "";
  }
  function verifySalePair(calls) {
    const kinds = calls.map((c) => c.summary?.kind);
    const trade = kinds.includes("trade") && !kinds.includes("sell");
    if (!kinds.includes("sell") && (!kinds.includes("approve") || trade)) {
      return true;
    }
    if (calls.length !== 2 || kinds[0] !== "approve" || kinds[1] !== "sell") {
      return false;
    }
    const a = calls[0]?.summary;
    const s = calls[1]?.summary;
    if (!a || !s) {
      return false;
    }
    return normalizeAddress2(a.token) === normalizeAddress2(s.token) && normalizeAddress2(a.recipient) === normalizeAddress2(s.recipient) && a.amount === s.amount && a.asset === s.asset;
  }
  function verifyStakeBatch(calls, chain) {
    const staking = calls.some((c) => c.summary?.kind.startsWith("stake_"));
    if (!staking) {
      return true;
    }
    return chain === 11155111 && calls.length === 2 && calls[0]?.summary.kind === "stake_approve" && calls[1]?.summary.kind === "stake_wrap" && calls[0].summary.amount === calls[1].summary.amount;
  }
  function verifyCCTPBatch(calls, chain) {
    const circle = calls.some((c) => c.summary?.kind.startsWith("cctp_"));
    if (!circle) {
      return true;
    }
    return chain === 11155111 && calls.length === 2 && calls[0]?.summary.kind === "cctp_approve" && calls[1]?.summary.kind === "cctp_burn" && calls[0].summary.amount === calls[1].summary.amount;
  }
  function verifyTradeBatch(calls, chain) {
    const lpBatch = calls.some((c) => c.summary?.kind.startsWith("lp_"));
    if (lpBatch) {
      if (chain !== 11155111) {
        return false;
      }
      const last = calls[calls.length - 1];
      if (!last || last.summary.kind !== "lp_mint" && last.summary.kind !== "lp_increase") {
        return false;
      }
      const lastData = (last.dataHex ?? "").toLowerCase().slice(2);
      const seen = /* @__PURE__ */ new Set();
      for (let i = 0; i < calls.length - 1; i++) {
        const c = calls[i];
        if (!c) {
          return false;
        }
        if (i === 0 && c.summary.kind === "weth_wrap") {
          continue;
        }
        const target = normalizeAddress2(c.to);
        if (c.summary.kind !== "lp_approve" || !target || seen.has(target)) {
          return false;
        }
        seen.add(target);
        let wordIdx = last.summary.kind === "lp_increase" ? 1 : 5;
        if (target === SEPOLIA_WETH) {
          wordIdx++;
        }
        const start = 8 + wordIdx * 64;
        if (lastData.length < start + 64) {
          return false;
        }
        const desired = wordUint2(lastData.slice(start, start + 64));
        if (desired <= 0n || desired.toString() !== c.summary.amount) {
          return false;
        }
      }
      return true;
    }
    const kinds = calls.map((c) => c.summary?.kind);
    const sale = kinds.includes("sell");
    const trade = calls.some((c) => c.summary?.kind === "trade" || c.summary?.kind === "approve" && !sale);
    if (!trade) {
      return true;
    }
    if (calls.length !== 2 || kinds[0] !== "approve" || kinds[1] !== "trade") {
      return false;
    }
    const a = calls[0]?.summary;
    const t = calls[1]?.summary;
    if (!a || !t) {
      return false;
    }
    const aToken = normalizeAddress2(a.token);
    const tToken = normalizeAddress2(t.token);
    return !!aToken && aToken === tToken && normalizeAddress2(calls[0]?.to) === tToken && a.amount === t.amount && normalizeAddress2(a.spender) === normalizeAddress2(t.spender);
  }
  function verifyBatchPairing(calls, chain) {
    const upgrades = calls.filter((c) => c.summary?.kind === "upgrade").length;
    if (upgrades > 0) {
      return upgrades === calls.length;
    }
    if (!verifyStakeBatch(calls, chain) || !verifyCCTPBatch(calls, chain)) {
      return false;
    }
    const morphoBatch = calls.some((c) => c.summary?.kind.startsWith("morpho_"));
    if (morphoBatch) {
      return chain === 11155111 && verifyMorphoBatch(calls);
    }
    return verifyTradeBatch(calls, chain) && verifySalePair(calls);
  }
  function isAtomicBatchSupported(capabilities, targetChainHex) {
    if (!capabilities || typeof capabilities !== "object") {
      return false;
    }
    const wantKey = targetChainHex.toLowerCase();
    const entries = Object.entries(capabilities);
    for (const [chainKey, capVal] of entries) {
      if (chainKey.toLowerCase() !== wantKey) {
        continue;
      }
      if (!capVal || typeof capVal !== "object") {
        return false;
      }
      const atomic = capVal.atomic;
      if (!atomic || typeof atomic !== "object") {
        return false;
      }
      const status = atomic.status;
      return status === "supported" || status === "ready";
    }
    return false;
  }
  function extractBatchCallID(resp) {
    if (typeof resp === "string" && resp.length > 0 && resp.length <= 128) {
      return resp;
    }
    if (resp && typeof resp === "object") {
      const id = resp.id;
      if (typeof id === "string" && id.length > 0 && id.length <= 128) {
        return id;
      }
    }
    return null;
  }
  function parseCallsStatus(raw) {
    if (!raw || typeof raw !== "object") {
      return { state: "failed", errorCode: "invalid_batch_status" };
    }
    const obj = raw;
    const receipts = Array.isArray(obj.receipts) ? obj.receipts : [];
    let firstHash;
    for (const r of receipts) {
      if (r && typeof r === "object") {
        const h = r.transactionHash;
        if (isTxHashHex(h)) {
          firstHash = h;
          break;
        }
      }
    }
    const status = obj.status;
    if (typeof status === "number") {
      if (status === 100) {
        return { state: "pending" };
      }
      if (status === 200) {
        return firstHash ? { state: "confirmed", txHash: firstHash } : { state: "failed", errorCode: "missing_batch_tx_hash" };
      }
      if (status >= 400) {
        return { state: "failed", errorCode: `batch_status_${String(status)}`, txHash: firstHash };
      }
    }
    if (typeof status === "string") {
      const upper = status.toUpperCase();
      if (upper === "PENDING") {
        return { state: "pending" };
      }
      if (upper === "CONFIRMED") {
        return firstHash ? { state: "confirmed", txHash: firstHash } : { state: "failed", errorCode: "missing_batch_tx_hash" };
      }
      return { state: "failed", errorCode: "batch_failed" };
    }
    if (firstHash) {
      return { state: "confirmed", txHash: firstHash };
    }
    return { state: "pending" };
  }
  function sanitizeLabel(raw, fallback) {
    if (typeof raw !== "string") {
      return fallback;
    }
    const cleaned = raw.replace(/[\x00-\x1f\x7f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]/g, "").trim();
    return cleaned.length > 0 ? cleaned.slice(0, 80) : fallback;
  }
  function chainIdHexOf(chainId) {
    return "0x" + chainId.toString(16);
  }
  async function verifyConnectedSignerAndChain(provider, expectedFrom, expectedChainId) {
    const wantFrom = normalizeAddress2(expectedFrom);
    if (!wantFrom) {
      return {
        ok: false,
        errorCode: "invalid_expected_signer",
        statusText: "Invalid expected signer address.",
        detailText: "Retry this operation from Access Layer."
      };
    }
    const accountsRaw = await safeRequest(provider, "eth_accounts");
    const accounts = Array.isArray(accountsRaw) ? accountsRaw : [];
    const activeAddress = typeof accounts[0] === "string" ? accounts[0] : "";
    const activeNorm = normalizeAddress2(activeAddress);
    if (!activeNorm) {
      return {
        ok: false,
        errorCode: "no_accounts",
        statusText: "Wallet account is not connected.",
        detailText: "Unlock your wallet extension and reconnect from Access Layer before signing."
      };
    }
    if (activeNorm !== wantFrom) {
      return {
        ok: false,
        errorCode: "signer_mismatch",
        statusText: "Wallet active account does not match the approved sender.",
        detailText: `Switch your wallet account to ${expectedFrom} and retry from Access Layer.`
      };
    }
    const chain = await ensureWalletChain((m, p) => safeRequest(provider, m, p), expectedChainId, extractErrorCode, walletErrorText);
    if (!chain.ok) {
      return chain;
    }
    return { ok: true, address: expectedFrom, chainIdHex: chain.chainIdHex };
  }
  function walletErrorText(err) {
    const raw = err && typeof err === "object" && typeof err.message === "string" ? err.message : typeof err === "string" ? err : "";
    return raw.replace(/[\u0000-\u001f\u007f]/g, " ").trim().slice(0, 300);
  }
  function grantFailureDetail(err, code) {
    let guidance = "Retry from Access Layer after checking your wallet extension.";
    if (code === 4200 || code === -32601) {
      guidance = "This wallet does not support the requested execution permission. Check its Advanced Permissions support for this network.";
    } else if (code === -32602) {
      guidance = "The wallet rejected the permission request parameters. Report this code and the wallet message below.";
    } else if (code === -32002) {
      guidance = "A wallet request is already pending. Open the extension and finish or reject it before retrying.";
    } else if (code === -32603) {
      guidance = "The wallet reported an internal error while processing the permission. Report your wallet version and the message below.";
    }
    const message = walletErrorText(err);
    return `${guidance}${code === null ? "" : ` Error code: ${code}.`}${message ? ` Wallet message: ${message}` : " The wallet supplied no error message."}`;
  }
  async function runBridge() {
    const statusEl = document.getElementById("status-text");
    const detailEl = document.getElementById("detail-text");
    const codeCardEl = document.getElementById("code-card");
    const matchingCodeEl = document.getElementById("matching-code");
    const opMetaEl = document.getElementById("op-meta");
    const pickerEl = document.getElementById("provider-picker");
    const providerListEl = document.getElementById("provider-list");
    const guidanceEl = document.getElementById("guidance-box");
    const callCardEl = document.getElementById("call-card");
    const callSummaryEl = document.getElementById("call-summary");
    const callDetailEl = document.getElementById("call-detail");
    const callTokensEl = document.getElementById("call-tokens");
    const callTargetEl = document.getElementById("call-target");
    const setStatus = (text, cls) => {
      if (!statusEl) return;
      statusEl.textContent = text;
      statusEl.className = cls ? `status-line ${cls}` : "status-line";
    };
    const setDetail = (text) => {
      if (detailEl) detailEl.textContent = text;
    };
    const setGuidance = (text) => {
      if (!guidanceEl) return;
      guidanceEl.textContent = text;
      guidanceEl.hidden = text.length === 0;
    };
    const rawHash = window.location.hash.startsWith("#") ? window.location.hash.slice(1) : "";
    if (window.location.hash !== "" || window.location.href.includes("#")) {
      window.history.replaceState(
        null,
        "",
        window.location.pathname + window.location.search
      );
    }
    if (!rawHash || !/^[0-9a-f]{64}$/i.test(rawHash)) {
      setStatus("Missing or invalid bridge session token.", "error");
      setDetail(
        "Start a wallet action from the Access Layer desktop app."
      );
      return;
    }
    let session;
    try {
      const resp = await fetch("/session", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ token: rawHash }),
        credentials: "omit",
        cache: "no-store",
        redirect: "error"
      });
      if (!resp.ok) {
        setStatus("This wallet bridge link is expired or already used.", "error");
        setDetail(
          `Session exchange rejected (HTTP ${resp.status}). Start a fresh request from Access Layer.`
        );
        return;
      }
      session = await resp.json();
    } catch {
      setStatus("Unable to reach the Access Layer desktop bridge.", "error");
      setDetail("Ensure the Access Layer desktop app is running and retry.");
      return;
    }
    if (codeCardEl && matchingCodeEl && opMetaEl) {
      codeCardEl.hidden = false;
      matchingCodeEl.textContent = session.matchingCode;
      if (session.kind === "switch" && session.targetChainName && session.targetChainId) {
        opMetaEl.textContent = `Requested action: Switch network to ${session.targetChainName} (chain ID ${session.targetChainId})`;
      } else if (session.signTx?.summary.kind.startsWith("stake_")) {
        const s = session.signTx.summary;
        opMetaEl.textContent = `Lido Sepolia: ${s.kind.slice(6)} ${s.amount} ${s.asset} base units for ${s.recipient ?? ""}.`;
      } else if (session.signTx?.summary.kind.startsWith("lend_")) {
        const s = session.signTx.summary;
        opMetaEl.textContent = `Aave Sepolia: ${s.kind.slice(5)} ${s.amount} ${s.asset} base units for ${s.recipient ?? ""}.`;
      } else if (session.kind === "sign_tx" && session.signTx && session.signTx.summary.kind === "trade") {
        const t = session.signTx.summary;
        opMetaEl.textContent = `Requested action: Trade ${t.amount} base units of ${t.asset} for at least ${t.minOut ?? "?"} base units of ${t.assetOut ?? "?"} on ${session.targetChainName ?? "configured chain"}`;
      } else if (session.kind === "sign_tx" && session.signTx) {
        const s = session.signTx.summary;
        if (s.kind === "swap") {
          opMetaEl.textContent = `Requested action: Sign a swap of ETH for token ${s.token ?? ""} through router ${s.recipient} on ${session.targetChainName ?? "configured chain"}`;
        } else if (s.kind === "eth" || s.kind === "erc20") {
          opMetaEl.textContent = describeTransferSummary(session.signTx.from, {
            to: session.signTx.to,
            valueHex: session.signTx.valueHex,
            dataHex: session.signTx.dataHex,
            summary: s
          }, session.targetChainName, session.targetChainId) ?? "Transaction payload did not match reviewed summary.";
        } else {
          const described = describeSignTx(session.signTx.from, {
            to: session.signTx.to,
            valueHex: session.signTx.valueHex,
            dataHex: session.signTx.dataHex,
            summary: s
          }, session.targetChainId);
          opMetaEl.textContent = described ?? "Transaction payload did not match reviewed summary.";
        }
      } else if (session.kind === "send_batch" && session.sendBatch && session.sendBatch.calls[1]?.summary.kind === "trade") {
        const t = session.sendBatch.calls[1].summary;
        opMetaEl.textContent = `Requested action: Approve and trade ${t.amount} base units of ${t.asset} for at least ${t.minOut ?? "?"} base units of ${t.assetOut ?? "?"} in one atomic batch on ${session.targetChainName ?? "configured chain"}`;
      } else if (session.kind === "sign_call" && session.signCall) {
        opMetaEl.textContent = `Requested action: Sign one contract call on ${session.targetChainName ?? "configured chain"}`;
      } else if (session.kind === "send_batch" && session.sendBatch && session.sendBatch.calls.every((c) => c.summary.kind === "upgrade")) {
        opMetaEl.textContent = `Requested action: Switch your account to a smart account (EIP-7702) on ${session.targetChainName ?? "configured chain"}. The calls send nothing.`;
      } else if (session.kind === "send_batch" && session.sendBatch) {
        opMetaEl.textContent = `Requested action: Sign atomic batch (${String(session.sendBatch.calls.length)} payments) on ${session.targetChainName ?? "configured chain"}`;
      } else if (session.kind === "send_calls" && session.sendCalls && Array.isArray(session.sendCalls.calls)) {
        opMetaEl.textContent = `Requested action: Sign ${String(session.sendCalls.calls.length)} contract calls together on ${session.targetChainName ?? "configured chain"}`;
      } else if (session.kind === "request_grant" && session.requestGrant) {
        opMetaEl.textContent = `Requested action: Approve ERC-7715 ${session.requestGrant.asset} spending permission on ${session.targetChainName ?? "configured chain"}`;
      } else if (session.kind === "disable_grant" && session.disableGrant) {
        opMetaEl.textContent = `Requested action: Revoke a spending permission on ${session.targetChainName ?? "configured chain"}`;
      } else if (session.kind === "railgun" && session.railgun) {
        const action = session.railgun.action;
        opMetaEl.textContent = action === "sync" ? "Requested action: Sync your Railgun private balance (no signature)" : action === "shield" ? "Requested action: Shield tokens into Railgun (wallet signature)" : action === "send" ? "Requested action: Send the Railgun transaction Access Layer reviewed (wallet signature)" : "Requested action: Private Railgun transfer (wallet signature)";
      } else {
        opMetaEl.textContent = "Requested action: Connect wallet (read address and chain ID only)";
      }
    }
    const preparedCall = session.kind === "sign_call" && session.signCall ? prepareSignCall(session.signCall, Date.now(), session.targetChainId ?? 0) : null;
    const preparedCalls = session.kind === "send_calls" && session.sendCalls ? prepareSendCalls(session.sendCalls, Date.now(), session.targetChainId ?? 0) : null;
    const preparedDisable = session.kind === "disable_grant" && session.disableGrant ? prepareDisableGrant(session.disableGrant) : null;
    const showCall = (summary, detail, tokens, targetLine) => {
      if (!callCardEl || !callSummaryEl || !callDetailEl || !callTokensEl || !callTargetEl) {
        return;
      }
      callSummaryEl.textContent = summary;
      callDetailEl.textContent = detail;
      callDetailEl.hidden = detail.length === 0;
      callTokensEl.textContent = tokens;
      callTokensEl.hidden = tokens.length === 0;
      callTargetEl.textContent = targetLine;
      callCardEl.hidden = false;
    };
    if (preparedCall?.ok) {
      showCall(preparedCall.summary, preparedCall.detail, preparedCall.tokens, `Contract: ${preparedCall.target}`);
      if (preparedCall.step && opMetaEl) {
        opMetaEl.textContent = `Requested action: Sign step ${String(preparedCall.step.index)} of ${String(preparedCall.step.count)} of the calls sent one at a time on ${session.targetChainName ?? "configured chain"}`;
      }
    }
    if (preparedCalls?.ok) {
      showCall(preparedCalls.summary, preparedCalls.detail, preparedCalls.tokens, preparedCalls.target);
    }
    if (preparedDisable?.ok) {
      showCall(preparedDisable.summary, preparedDisable.detail, "", `Contract: ${preparedDisable.target}`);
    }
    let submitted = false;
    const submitResult = async (body) => {
      if (submitted) {
        return false;
      }
      submitted = true;
      try {
        const resp = await fetch("/result", {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            "X-Bridge-Session": session.sessionToken
          },
          body: JSON.stringify(body),
          credentials: "omit",
          cache: "no-store",
          redirect: "error"
        });
        if ((resp.status === 400 || resp.status === 413) && body.status === "ok") {
          submitted = false;
          const reported = await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName: body.providerName,
            errorCode: "invalid_wallet_response"
          });
          setStatus("The wallet returned an address or chain ID Access Layer could not accept.", "error");
          setDetail(
            reported ? "Nothing was saved. Check the wallet extension, then retry from Access Layer." : "Nothing was saved. Retry from Access Layer."
          );
          return false;
        }
        if (resp.status === 500) {
          setStatus("Access Layer could not save the wallet result.", "error");
          setDetail("Nothing was saved. Retry from Access Layer.");
          return false;
        }
        if (!resp.ok) {
          setStatus("Operation is no longer active in Access Layer.", "error");
          setDetail(
            `Result was not accepted (HTTP ${resp.status}). The operation may have been canceled, expired, or superseded.`
          );
          return false;
        }
        return true;
      } catch {
        setStatus("Failed to deliver result to Access Layer.", "error");
        return false;
      }
    };
    const genericSignKinds = /* @__PURE__ */ new Set([
      "flash_deploy",
      "flash_arb",
      "bridge_deposit",
      "cctp_approve",
      "cctp_burn",
      "gmx_order",
      "gmx_cancel",
      "eth",
      "erc20",
      "approve",
      "weth_wrap",
      "lp_approve",
      "lp_mint",
      "lp_increase",
      "lp_decrease",
      "lp_collect",
      "lp_burn",
      "morpho_approve",
      "morpho_vault_deposit",
      "morpho_vault_withdraw",
      "morpho_vault_redeem",
      "morpho_supply",
      "morpho_withdraw",
      "morpho_collateral_supply",
      "morpho_collateral_withdraw",
      "morpho_borrow",
      "morpho_repay",
      "morpho_market_create",
      "morpho_vault_create",
      "morpho_myvault_withdraw",
      "morpho_myvault_redeem",
      "morpho_vault_cap",
      "morpho_vault_accept_cap",
      "morpho_vault_queue",
      "morpho_vault_reallocate",
      "morpho_vault_fee_recipient",
      "morpho_vault_fee",
      "morpho_vault_name",
      "morpho_vault_symbol"
    ]);
    if (session.kind === "sign_tx" && session.signTx && session.signTx.summary && (session.signTx.summary.kind === "morpho_approve" || session.signTx.summary.kind === "morpho_approve_vault" || genericSignKinds.has(session.signTx.summary.kind) && describeSignTx(session.signTx.from, {
      to: session.signTx.to,
      valueHex: session.signTx.valueHex,
      dataHex: session.signTx.dataHex,
      summary: session.signTx.summary
    }, session.targetChainId) === null)) {
      setStatus("Transaction payload did not match reviewed summary.", "error");
      setDetail("No wallet signature was requested.");
      await submitResult({
        operationId: session.operationId,
        status: "error",
        errorCode: payloadMismatchErrorCode()
      });
      return;
    }
    const runRailgunSend = async (request, wallet) => {
      const rg = session.railgun;
      const calls = rg.calls ?? [];
      const deadline = (rg.deadlineMs ?? Date.now() + 3e5) - 3e4;
      const fail = async (status, code, text) => {
        setStatus(text, "error");
        await submitResult({ operationId: session.operationId, status, errorCode: code, providerName: wallet.providerName });
      };
      if (calls.length < 1 || calls.length > 2 || !/^[0-9a-f]{64}$/.test(rg.proxyToken ?? "")) {
        await fail("error", "railgun_bad_session", "The Railgun transaction could not be prepared.");
        return;
      }
      let txHash;
      let batchCallId;
      try {
        setStatus("Approve the Railgun transaction in your wallet.");
        if (calls.length === 1) {
          const c = calls[0];
          const hash = await request("eth_sendTransaction", [{ from: rg.from, to: c.to, data: c.data, value: c.valueHex, chainId: "0x" + rg.chainId.toString(16) }]);
          if (!isTxHashHex(hash)) throw new Error("wallet returned no transaction hash");
          txHash = hash;
        } else {
          const resp = await request("wallet_sendCalls", [{
            version: "2.0.0",
            from: rg.from,
            chainId: "0x" + rg.chainId.toString(16),
            atomicRequired: true,
            calls: calls.map((c) => ({ to: c.to, data: c.data, value: c.valueHex }))
          }]);
          const id = typeof resp === "string" ? resp : resp?.id;
          if (typeof id !== "string" || id.length === 0 || id.length > 256) throw new Error("wallet returned no batch id");
          batchCallId = id;
          setStatus("Waiting for the transaction to be mined...");
          while (Date.now() < deadline) {
            const st = parseCallsStatus(await request("wallet_getCallsStatus", [id]).catch(() => null));
            if (st.state === "confirmed") {
              txHash = st.txHash;
              break;
            }
            if (st.state === "failed") {
              const onChain = !!st.txHash;
              if (st.txHash) setDetail(st.txHash);
              await fail(
                "error",
                onChain ? "railgun_tx_reverted" : "railgun_batch_not_sent",
                onChain ? "The Railgun transaction failed on chain." : "Your wallet did not put the transaction on chain."
              );
              return;
            }
            await new Promise((resolve) => window.setTimeout(resolve, 3e3));
          }
        }
      } catch (err) {
        const code = err?.code;
        if (code === 4001 || code === "ACTION_REJECTED") {
          await fail("rejected", "user_rejected", "You declined the transaction in your wallet.");
        } else {
          await fail("error", "wallet_send_failed", "The wallet could not send the transaction.");
        }
        return;
      }
      if (txHash) {
        setStatus("Waiting for the transaction to be mined...");
        setDetail(txHash);
        while (Date.now() < deadline) {
          const resp = await fetch(`/railgun/p/${rg.proxyToken}/rpc`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            cache: "no-store",
            body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "eth_getTransactionReceipt", params: [txHash] })
          }).catch(() => null);
          const body = resp && resp.ok ? await resp.json().catch(() => null) : null;
          const status = body?.result?.status;
          if (status === "0x1") break;
          if (typeof status === "string") {
            await fail("error", "railgun_tx_reverted", "The Railgun transaction failed on chain.");
            return;
          }
          await new Promise((resolve) => window.setTimeout(resolve, 4e3));
        }
      }
      const accepted = await submitResult({
        operationId: session.operationId,
        status: "ok",
        address: wallet.address,
        chainIdHex: wallet.chainIdHex,
        providerName: wallet.providerName,
        txHash,
        batchCallId
      });
      if (accepted) {
        setStatus("Sent. Access Layer updates your private balance in the background.", "ok");
        setDetail("You can close this tab.");
      }
    };
    const runRailgun = async (request, wallet) => {
      const rg = session.railgun;
      if (!rg) {
        await submitResult({ operationId: session.operationId, status: "error", errorCode: "railgun_bad_session" });
        return;
      }
      let mod;
      try {
        mod = await loadRailgun();
      } catch {
        setStatus("The Railgun engine could not load.", "error");
        await submitResult({ operationId: session.operationId, status: "error", errorCode: "railgun_load_failed" });
        return;
      }
      const outcome = await mod.run(rg, {
        request,
        status: (text, detail) => {
          setStatus(text);
          setDetail(detail ?? "");
        },
        callsStatus: async (id) => parseCallsStatus(await request("wallet_getCallsStatus", [id]))
      });
      session.railgun = void 0;
      if (outcome.status !== "ok") {
        setStatus(outcome.status === "rejected" ? "The Railgun operation was declined." : "The Railgun operation failed.", "error");
        await submitResult({ operationId: session.operationId, status: outcome.status, errorCode: outcome.errorCode, providerName: wallet?.providerName });
        return;
      }
      const accepted = await submitResult({
        operationId: session.operationId,
        status: "ok",
        ...wallet ? { address: wallet.address, chainIdHex: wallet.chainIdHex, providerName: wallet.providerName } : {},
        zkAddress: outcome.zkAddress,
        spendingPublicKey: outcome.spendingPublicKeyHex,
        balances: outcome.balances,
        scanComplete: outcome.scanComplete,
        scanPercent: outcome.scanPercent,
        txHash: outcome.txHash,
        batchCallId: outcome.batchCallId
      });
      if (accepted) {
        setStatus(
          rg.action === "sync" ? outcome.scanComplete ? "Private balance synced." : `Sync paused at ${outcome.scanPercent ?? 0}%. Start it again in Access Layer to continue.` : outcome.scanComplete ? "Mined. Private balance updated." : outcome.balances === void 0 && outcome.scanPercent === void 0 ? "Sent to your wallet. It was not mined yet when this page stopped waiting." : "Mined. The balance update did not finish; sync again in Access Layer.",
          "ok"
        );
        setDetail(outcome.scanComplete || !outcome.detail ? "You can close this tab." : `${outcome.detail} You can close this tab.`);
      }
    };
    if (session.kind === "railgun" && session.railgun?.action === "sync") {
      await runRailgun(() => Promise.reject(new Error("no wallet for sync")), null);
      return;
    }
    setStatus("Discovering browser wallets (EIP-6963)...");
    const discovered = [];
    const seenKeys = /* @__PURE__ */ new Set();
    const onAnnounce = (event) => {
      const custom = event;
      const detail = custom.detail;
      if (!detail || !detail.provider || typeof detail.provider.request !== "function") {
        return;
      }
      const info = detail.info ?? {};
      const dedupKey = typeof info.uuid === "string" && info.uuid.length > 0 ? info.uuid : `${String(info.rdns ?? "")}|${String(info.name ?? "")}`;
      if (seenKeys.has(dedupKey)) {
        return;
      }
      seenKeys.add(dedupKey);
      discovered.push(detail);
    };
    window.addEventListener("eip6963:announceProvider", onAnnounce);
    window.dispatchEvent(new Event("eip6963:requestProvider"));
    await new Promise((resolve) => window.setTimeout(resolve, 250));
    window.removeEventListener("eip6963:announceProvider", onAnnounce);
    if (discovered.length === 0) {
      setStatus("No EIP-6963 browser wallet detected.", "error");
      setDetail(
        "Open the browser profile that has your Ethereum wallet extension (such as MetaMask) installed and unlocked, then retry from Access Layer."
      );
      await submitResult({
        operationId: session.operationId,
        status: "no_provider",
        errorCode: "no_provider"
      });
      return;
    }
    const executeWithProvider = async (entry) => {
      if (pickerEl) {
        pickerEl.hidden = true;
      }
      const providerName = sanitizeLabel(entry.info?.name, "Browser Wallet");
      const provider = entry.provider;
      const sendReviewedCall = async (from, targetChainId, tx, waitingDetail) => {
        try {
          const guard = await verifyConnectedSignerAndChain(provider, from, targetChainId);
          if (!guard.ok) {
            setStatus(guard.statusText, "error");
            setDetail(guard.detailText);
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: guard.errorCode,
              errorMessage: guard.errorMessage
            });
            return;
          }
          setStatus(`Waiting for ${providerName} transaction signature...`);
          setDetail(waitingDetail);
          const txHashRaw = await safeRequest(provider, "eth_sendTransaction", [
            {
              from: guard.address,
              to: tx.to,
              value: tx.value,
              data: tx.data,
              gas: tx.gas,
              chainId: chainIdHexOf(targetChainId)
            }
          ]);
          if (!isTxHashHex(txHashRaw)) {
            setStatus("Wallet returned an invalid transaction hash.", "error");
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "invalid_tx_hash"
            });
            return;
          }
          const accepted = await submitResult({
            operationId: session.operationId,
            status: "ok",
            address: guard.address,
            chainIdHex: guard.chainIdHex,
            txHash: txHashRaw,
            providerName
          });
          if (accepted) {
            setStatus("Transaction submitted.", "ok");
            setDetail(`Reported transaction ${txHashRaw}. You may return to Access Layer and close this tab.`);
          }
        } catch (err) {
          const code = extractErrorCode(err);
          if (code === 4001) {
            setStatus("Transaction rejected in wallet.", "error");
            setDetail("No transaction was sent.");
            await submitResult({
              operationId: session.operationId,
              status: "rejected",
              providerName,
              errorCode: "4001"
            });
            return;
          }
          setStatus("Transaction signing failed.", "error");
          setDetail("Check your wallet extension and retry from Access Layer.");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: code !== null ? String(code) : "sign_error"
          });
        }
      };
      const sendAtomicCalls = async (from, targetChainId, targetChainHex, calls, texts) => {
        let sent = false;
        try {
          const guard = await verifyConnectedSignerAndChain(
            provider,
            from,
            targetChainId
          );
          if (!guard.ok) {
            setStatus(guard.statusText, "error");
            setDetail(guard.detailText);
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: guard.errorCode,
              errorMessage: guard.errorMessage
            });
            return;
          }
          let atomicOK = false;
          try {
            const caps = await safeRequest(provider, "wallet_getCapabilities", [
              guard.address,
              [targetChainHex]
            ]);
            atomicOK = isAtomicBatchSupported(caps, targetChainHex);
          } catch {
            atomicOK = false;
          }
          if (!atomicOK) {
            setStatus(texts.unsupportedStatus, "error");
            setDetail(texts.unsupportedDetail);
            await submitResult({
              operationId: session.operationId,
              status: "atomic_unsupported",
              providerName,
              errorCode: "atomic_unsupported"
            });
            return;
          }
          setStatus(`Waiting for ${providerName} atomic batch confirmation...`);
          setDetail(texts.waitingDetail);
          const formattedCalls = calls.map((c) => {
            const out = { to: c.to, value: c.valueHex };
            if (c.dataHex && c.dataHex !== "0x") {
              out.data = c.dataHex;
            }
            return out;
          });
          const sendResp = await safeRequest(provider, "wallet_sendCalls", [
            {
              version: "2.0.0",
              chainId: targetChainHex,
              from: guard.address,
              atomicRequired: true,
              calls: formattedCalls
            }
          ]);
          const batchCallId = extractBatchCallID(sendResp);
          if (!batchCallId) {
            setStatus("Wallet did not return a valid batch call ID.", "error");
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "invalid_batch_call_id"
            });
            return;
          }
          sent = true;
          setStatus("Waiting for batch transaction hash...");
          let resolvedHash;
          let failedCode;
          for (let attempt = 0; attempt < MAX_BATCH_POLLS; attempt++) {
            const statusRaw = await safeRequest(provider, "wallet_getCallsStatus", [
              batchCallId
            ]);
            const parsed = parseCallsStatus(statusRaw);
            if (parsed.state === "confirmed" && parsed.txHash) {
              resolvedHash = parsed.txHash;
              break;
            }
            if (parsed.state === "failed") {
              failedCode = parsed.errorCode ?? "batch_failed";
              break;
            }
            await new Promise((resolve) => window.setTimeout(resolve, BATCH_POLL_INTERVAL_MS));
          }
          if (!resolvedHash) {
            if (failedCode === void 0) {
              setStatus(BATCH_STATUS_UNKNOWN_TEXT, "error");
              setDetail(BATCH_STATUS_UNKNOWN_DETAIL);
            } else {
              setStatus("Batch transaction did not complete.", "error");
            }
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: failedCode ?? "batch_timeout"
            });
            return;
          }
          const accepted = await submitResult({
            operationId: session.operationId,
            status: "ok",
            address: guard.address,
            chainIdHex: guard.chainIdHex,
            batchCallId,
            txHash: resolvedHash,
            providerName
          });
          if (accepted) {
            setStatus("Atomic batch submitted.", "ok");
            setDetail(
              `Reported batch transaction ${resolvedHash}. You may return to Access Layer and close this tab.`
            );
          }
        } catch (err) {
          if (sent) {
            setStatus(BATCH_STATUS_UNKNOWN_TEXT, "error");
            setDetail(BATCH_STATUS_UNKNOWN_DETAIL);
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "batch_status_unknown"
            });
            return;
          }
          const code = extractErrorCode(err);
          if (code === 4001) {
            setStatus("Atomic batch rejected in wallet.", "error");
            setDetail(texts.rejectedDetail);
            await submitResult({
              operationId: session.operationId,
              status: "rejected",
              providerName,
              errorCode: "4001"
            });
            return;
          }
          setStatus("Atomic batch failed.", "error");
          setDetail("Check your wallet extension and retry from Access Layer.");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: code !== null ? String(code) : "batch_error"
          });
        }
      };
      const refuseCall = async (statusText, errorCode) => {
        setStatus(statusText, "error");
        setDetail("No wallet signature was requested.");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode
        });
      };
      if (session.kind === "connect") {
        setStatus(`Waiting for ${providerName} connection approval...`);
        setDetail("Approve the account access request in your wallet extension.");
        try {
          const accountsRaw = await safeRequest(provider, "eth_requestAccounts");
          const accounts = Array.isArray(accountsRaw) ? accountsRaw : [];
          const address = typeof accounts[0] === "string" ? accounts[0] : "";
          if (!address) {
            setStatus("Wallet returned no accounts.", "error");
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "no_accounts"
            });
            return;
          }
          const chainRaw = await safeRequest(provider, "eth_chainId");
          const chainIdHex = typeof chainRaw === "string" ? chainRaw : "";
          const accepted = await submitResult({
            operationId: session.operationId,
            status: "ok",
            address,
            chainIdHex,
            providerName
          });
          if (accepted) {
            setStatus("Wallet connected.", "ok");
            setDetail(
              `Reported address ${address} on chain ${chainIdHex}. You may return to Access Layer and close this tab.`
            );
          }
        } catch (err) {
          const code = extractErrorCode(err);
          if (code === 4001) {
            setStatus("Connection rejected in wallet.", "error");
            setDetail("No account was shared with Access Layer.");
            await submitResult({
              operationId: session.operationId,
              status: "rejected",
              providerName,
              errorCode: "4001"
            });
            return;
          }
          setStatus("Wallet connection failed.", "error");
          setDetail("Check that your wallet extension is unlocked and try again.");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: code !== null ? String(code) : "provider_error"
          });
        }
        return;
      }
      if (session.kind === "switch") {
        const targetHex = session.targetChainHex ?? "";
        const targetName = session.targetChainName ?? "target network";
        setStatus(`Requesting ${providerName} to switch to ${targetName}...`);
        setDetail("Approve the network switch prompt in your wallet extension.");
        try {
          await safeRequest(provider, "wallet_switchEthereumChain", [
            { chainId: targetHex }
          ]);
          const chainRaw = await safeRequest(provider, "eth_chainId");
          const chainIdHex = typeof chainRaw === "string" ? chainRaw : "";
          const parsedChainId = parseChainHex(chainIdHex);
          if (session.targetChainId !== void 0 && parsedChainId !== session.targetChainId) {
            setStatus(`Wallet did not switch to ${targetName}.`, "error");
            setDetail(
              `Wallet reported chain ${chainIdHex || "unknown"} instead of ${targetHex}. Retry from Access Layer.`
            );
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "chain_mismatch"
            });
            return;
          }
          const accountsRaw = await safeRequest(provider, "eth_accounts");
          const accounts = Array.isArray(accountsRaw) ? accountsRaw : [];
          const address = typeof accounts[0] === "string" ? accounts[0] : "";
          if (!address) {
            setStatus("Wallet account unavailable after network switch.", "error");
            setDetail("Reconnect your wallet from Access Layer to share an account.");
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "no_accounts"
            });
            return;
          }
          const accepted = await submitResult({
            operationId: session.operationId,
            status: "ok",
            address,
            chainIdHex,
            providerName
          });
          if (accepted) {
            setStatus(`Switched to ${targetName}.`, "ok");
            setDetail(
              `Confirmed account ${address} on chain ${chainIdHex}. You may return to Access Layer and close this tab.`
            );
          }
        } catch (err) {
          const code = extractErrorCode(err);
          if (code === 4902) {
            setStatus(`${targetName} is not configured in ${providerName}.`, "error");
            const localRpc = localTestNetworkURL(session);
            if (localRpc) {
              setDetail("Access Layer does not call wallet_addEthereumChain. Add the local test network in your wallet with these details.");
              setGuidance(
                `Add the local test network manually in your wallet extension:
- Network Name: Local test network
- Chain ID: ${String(session.targetChainId ?? "")} (${targetHex})
- RPC URL: ${localRpc}
- Currency Symbol: ETH

After adding the network in your wallet, return to Access Layer and click Switch Network again.`
              );
            } else {
              setDetail("Access Layer does not call wallet_addEthereumChain or expose your RPC URL.");
              setGuidance(
                `Add ${targetName} manually in your wallet extension:
- Network Name: ${targetName}
- Chain ID: ${String(session.targetChainId ?? "")} (${targetHex})
- RPC URL: enter your own RPC URL (for local Anvil, ensure wallet and Access Layer point to the same loopback node)

After adding the network in your wallet, return to Access Layer and click Switch Network again.`
              );
            }
            await submitResult({
              operationId: session.operationId,
              status: "unrecognized_chain",
              providerName,
              errorCode: "4902"
            });
            return;
          }
          if (code === 4001) {
            setStatus("Network switch rejected in wallet.", "error");
            setDetail("Your wallet network was left unchanged.");
            await submitResult({
              operationId: session.operationId,
              status: "rejected",
              providerName,
              errorCode: "4001"
            });
            return;
          }
          setStatus("Network switch failed.", "error");
          setDetail("Ensure your wallet extension is unlocked and retry from Access Layer.");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: code !== null ? String(code) : "switch_error"
          });
        }
        return;
      }
      if (session.kind === "sign_tx") {
        const signReq = session.signTx;
        const targetChainId = session.targetChainId;
        if (!signReq || !targetChainId) {
          setStatus("Invalid signing session payload.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_session_payload"
          });
          return;
        }
        if (signReq.summary.kind === "morpho_approve" || signReq.summary.kind === "morpho_approve_vault" || !verifyCallAgainstSummary(signReq.from, {
          to: signReq.to,
          valueHex: signReq.valueHex,
          dataHex: signReq.dataHex,
          summary: signReq.summary
        }, targetChainId)) {
          setStatus("Transaction payload did not match reviewed summary.", "error");
          setDetail("No wallet signature was requested.");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: payloadMismatchErrorCode()
          });
          return;
        }
        const maxFeeHex = signReq.maxFeePerGasHex ?? "";
        const tipHex = signReq.maxPriorityFeePerGasHex ?? "";
        if (tipHex !== "" && (!/^0x[0-9a-f]+$/i.test(tipHex) || !/^0x[0-9a-f]+$/i.test(maxFeeHex) || BigInt(tipHex) > BigInt(maxFeeHex))) {
          setStatus("Invalid signing session payload.", "error");
          await submitResult({ operationId: session.operationId, status: "error", providerName, errorCode: "invalid_session_payload" });
          return;
        }
        if (maxFeeHex !== "") {
          const validFee = /^0x[0-9a-f]+$/i.test(maxFeeHex);
          if (!validFee || BigInt(maxFeeHex) <= 0n) {
            setStatus("Invalid signing session payload.", "error");
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "invalid_session_payload"
            });
            return;
          }
        }
        try {
          const guard = await verifyConnectedSignerAndChain(
            provider,
            signReq.from,
            targetChainId
          );
          if (!guard.ok) {
            setStatus(guard.statusText, "error");
            setDetail(guard.detailText);
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: guard.errorCode,
              errorMessage: guard.errorMessage
            });
            return;
          }
          setStatus(`Waiting for ${providerName} transaction signature...`);
          setDetail("Confirm the reviewed transaction in your wallet extension.");
          const txParam = {
            from: guard.address,
            to: signReq.to,
            value: signReq.valueHex,
            chainId: chainIdHexOf(targetChainId)
          };
          if (signReq.dataHex && signReq.dataHex !== "0x") {
            txParam.data = signReq.dataHex;
          }
          if (maxFeeHex !== "") {
            txParam.maxFeePerGas = maxFeeHex;
            if (tipHex !== "") txParam.maxPriorityFeePerGas = tipHex;
          }
          const txHashRaw = await safeRequest(provider, "eth_sendTransaction", [txParam]);
          if (!isTxHashHex(txHashRaw)) {
            setStatus("Wallet returned an invalid transaction hash.", "error");
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "invalid_tx_hash"
            });
            return;
          }
          if (targetChainId === 421614) {
            try {
              await safeRequest(provider, "wallet_switchEthereumChain", [{ chainId: "0xaa36a7" }]);
            } catch {
            }
          }
          const accepted = await submitResult({
            operationId: session.operationId,
            status: "ok",
            address: guard.address,
            chainIdHex: guard.chainIdHex,
            txHash: txHashRaw,
            providerName
          });
          if (accepted) {
            setStatus("Transaction submitted.", "ok");
            setDetail(
              `Reported transaction ${txHashRaw}. You may return to Access Layer and close this tab.`
            );
          }
        } catch (err) {
          const code = extractErrorCode(err);
          const message = walletErrorText(err);
          if (code === 4001) {
            setStatus("Transaction rejected in wallet.", "error");
            setDetail("No transaction was sent.");
            await submitResult({
              operationId: session.operationId,
              status: "rejected",
              providerName,
              errorCode: "4001",
              errorMessage: message
            });
            return;
          }
          setStatus("Transaction signing failed.", "error");
          setDetail(
            message ? `The wallet reported: ${message}` : "Check your wallet extension and retry from Access Layer."
          );
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: code !== null ? String(code) : "sign_error",
            errorMessage: message
          });
        }
        return;
      }
      if (session.kind === "sign_call") {
        const callReq = session.signCall;
        const targetChainId = session.targetChainId;
        if (!callReq || !preparedCall || !targetChainId) {
          await refuseCall("Invalid contract call session payload.", "invalid_session_payload");
          return;
        }
        if (!preparedCall.ok) {
          await refuseCall("Contract call did not match the reviewed plan step.", preparedCall.errorCode);
          return;
        }
        await sendReviewedCall(
          callReq.from,
          targetChainId,
          { to: callReq.to, value: callReq.valueHex, data: callReq.dataHex, gas: callReq.gasHex },
          "Confirm the contract call described above in your wallet extension."
        );
        return;
      }
      if (session.kind === "send_batch") {
        const batchReq = session.sendBatch;
        const targetChainId = session.targetChainId;
        const targetChainHex = session.targetChainHex;
        if (!batchReq || !targetChainId || !targetChainHex || !Array.isArray(batchReq.calls) || batchReq.calls.length < MIN_BATCH_CALLS2 || batchReq.calls.length > MAX_BATCH_CALLS2) {
          setStatus("Invalid atomic batch session payload.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_session_payload"
          });
          return;
        }
        const callsValid = batchReq.calls.every((call) => verifyCallAgainstSummary(batchReq.from, call, targetChainId));
        if (!callsValid || !verifyBatchPairing(batchReq.calls, targetChainId)) {
          setStatus("One or more batch calls did not match reviewed summaries.", "error");
          setDetail("No wallet batch signature was requested.");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "payload_summary_mismatch"
          });
          return;
        }
        const upgrade = batchReq.calls.every((c) => c.summary.kind === "upgrade");
        await sendAtomicCalls(batchReq.from, targetChainId, targetChainHex, batchReq.calls, upgrade ? {
          unsupportedStatus: "This wallet cannot switch to a smart account on this network.",
          unsupportedDetail: "Nothing was sent. The wallet reports no atomic batches here, so it offers no EIP-7702 upgrade.",
          waitingDetail: "Accept the switch to a smart account in your wallet extension, then confirm the batch. It sends nothing.",
          rejectedDetail: "The account was not switched."
        } : {
          unsupportedStatus: "Atomic batching is not supported by this wallet on this network.",
          unsupportedDetail: "No transactions were sent. You can approve each payment individually.",
          waitingDetail: `Confirm the atomic batch of ${String(batchReq.calls.length)} payments in your wallet extension.`,
          rejectedDetail: "No payments in the batch were sent."
        });
        return;
      }
      if (session.kind === "send_calls") {
        const callsReq = session.sendCalls;
        const targetChainId = session.targetChainId;
        const targetChainHex = session.targetChainHex;
        if (!callsReq || !preparedCalls || !targetChainId || !targetChainHex) {
          await refuseCall("Invalid contract call batch session payload.", "invalid_session_payload");
          return;
        }
        if (!preparedCalls.ok) {
          await refuseCall("Contract calls did not match the reviewed plan steps.", preparedCalls.errorCode);
          return;
        }
        await sendAtomicCalls(callsReq.from, targetChainId, targetChainHex, callsReq.calls, {
          unsupportedStatus: SEQUENTIAL_FALLBACK_TEXT,
          unsupportedDetail: "No transaction was sent from this page. Return to Access Layer to continue.",
          waitingDetail: `Confirm the ${String(callsReq.calls.length)} contract calls described above in your wallet extension.`,
          rejectedDetail: "No call in the batch was sent."
        });
        return;
      }
      if (session.kind === "request_grant") {
        const grantReq = session.requestGrant;
        const targetChainId = session.targetChainId;
        const targetChainHex = session.targetChainHex;
        if (!grantReq || !targetChainId || !targetChainHex) {
          setStatus("Invalid permission grant session payload.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_session_payload"
          });
          return;
        }
        try {
          const guard = await verifyConnectedSignerAndChain(
            provider,
            grantReq.from,
            targetChainId
          );
          if (!guard.ok) {
            setStatus(guard.statusText, "error");
            setDetail(guard.detailText);
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: guard.errorCode,
              errorMessage: guard.errorMessage
            });
            return;
          }
          setStatus(`Waiting for ${providerName} ERC-7715 permission approval...`);
          setDetail("Review and confirm the delegated spending grant in your wallet extension.");
          const permData = { startTime: grantReq.startTime };
          if (grantReq.permissionType.endsWith("-allowance")) {
            permData.allowanceAmount = grantReq.allowanceHex;
          } else {
            permData.periodAmount = grantReq.periodAmountHex;
            permData.periodDuration = grantReq.periodSeconds;
          }
          if (grantReq.token) {
            permData.tokenAddress = grantReq.token;
          }
          if (grantReq.justification) {
            permData.justification = grantReq.justification;
          }
          const erc7715Req = {
            chainId: targetChainHex,
            from: grantReq.from,
            to: grantReq.sessionSigner,
            permission: {
              type: grantReq.permissionType,
              data: permData,
              isAdjustmentAllowed: false
            },
            // An x402 budget (DA-51) has no payee: each payment's redelegation names one.
            rules: grantReq.x402 && grantReq.recipients.length === 0 ? [{ type: "expiry", data: { timestamp: grantReq.expiry } }] : [
              { type: "expiry", data: { timestamp: grantReq.expiry } },
              { type: "payee", data: { addresses: grantReq.recipients } }
            ]
          };
          const grantResp = await safeRequest(
            provider,
            "wallet_requestExecutionPermissions",
            [erc7715Req]
          );
          if (!grantResp || typeof grantResp !== "object") {
            setStatus("Wallet returned an empty or invalid grant response.", "error");
            await submitResult({
              operationId: session.operationId,
              status: "error",
              providerName,
              errorCode: "invalid_grant_json"
            });
            return;
          }
          const accepted = await submitResult({
            operationId: session.operationId,
            status: "ok",
            address: guard.address,
            chainIdHex: guard.chainIdHex,
            rawGrantJson: grantResp,
            providerName
          });
          if (accepted) {
            setStatus("Spending permission granted.", "ok");
            setDetail("You may return to Access Layer and close this tab.");
          }
        } catch (err) {
          const code = extractErrorCode(err);
          if (code === 4001) {
            setStatus("Permission grant rejected in wallet.", "error");
            setDetail("No delegated permission was created.");
            await submitResult({
              operationId: session.operationId,
              status: "rejected",
              providerName,
              errorCode: "4001"
            });
            return;
          }
          setStatus("Permission grant request failed.", "error");
          setDetail(grantFailureDetail(err, code));
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: code !== null ? String(code) : "grant_error"
          });
        }
        return;
      }
      if (session.kind === "disable_grant") {
        const disableReq = session.disableGrant;
        const targetChainId = session.targetChainId;
        if (!disableReq || !preparedDisable || !targetChainId) {
          await refuseCall("Invalid revoke session payload.", "invalid_session_payload");
          return;
        }
        if (!preparedDisable.ok) {
          await refuseCall("Revoke request did not match the reviewed grant.", preparedDisable.errorCode);
          return;
        }
        await sendReviewedCall(
          disableReq.from,
          targetChainId,
          { to: disableReq.to, value: disableReq.valueHex, data: disableReq.dataHex, gas: disableReq.gasHex },
          "Confirm the revoke described above in your wallet extension."
        );
        return;
      }
      if (session.kind === "railgun" && session.railgun) {
        const guard = await verifyConnectedSignerAndChain(provider, session.railgun.from, session.railgun.chainId);
        if (!guard.ok) {
          setStatus(guard.statusText, "error");
          setDetail(guard.detailText);
          await submitResult({ operationId: session.operationId, status: "error", providerName, errorCode: guard.errorCode, errorMessage: guard.errorMessage });
          return;
        }
        const walletInfo = { address: guard.address, chainIdHex: guard.chainIdHex, providerName };
        if (session.railgun.action === "send") {
          await runRailgunSend((method, params) => safeRequest(provider, method, params), walletInfo);
          return;
        }
        await runRailgun((method, params) => safeRequest(provider, method, params), walletInfo);
        return;
      }
      setStatus("Unsupported wallet bridge operation.", "error");
      await submitResult({
        operationId: session.operationId,
        status: "error",
        providerName,
        errorCode: "unsupported_kind"
      });
    };
    if (discovered.length === 1 && discovered[0]) {
      await executeWithProvider(discovered[0]);
      return;
    }
    setStatus("Choose a wallet to continue.");
    setDetail("Select one of the detected browser wallet extensions below.");
    if (pickerEl && providerListEl) {
      pickerEl.hidden = false;
      for (const entry of discovered) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "provider-btn";
        const nameEl = document.createElement("span");
        nameEl.className = "provider-name";
        nameEl.textContent = sanitizeLabel(entry.info?.name, "Unnamed Wallet");
        const rdnsEl = document.createElement("span");
        rdnsEl.className = "provider-rdns";
        rdnsEl.textContent = sanitizeLabel(entry.info?.rdns, "unknown.rdns");
        btn.appendChild(nameEl);
        btn.appendChild(rdnsEl);
        btn.addEventListener("click", () => {
          for (const child of Array.from(providerListEl.querySelectorAll("button"))) {
            child.disabled = true;
          }
          void executeWithProvider(entry);
        });
        providerListEl.appendChild(btn);
      }
    }
  }
  if (typeof window !== "undefined" && typeof document !== "undefined") {
    try {
      startWalletBackground();
    } catch {
    }
    void runBridge();
  }
})();

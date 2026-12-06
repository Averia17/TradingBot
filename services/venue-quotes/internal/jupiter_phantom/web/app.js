"use strict";

(() => {
  const chain = "solana:mainnet";
  const signatureFeature = "solana:signTransaction";
  const sessionValid = window.location.protocol === "https:" ||
    (window.location.protocol === "http:" && ["127.0.0.1", "localhost", "[::1]"].includes(window.location.hostname));
  const base58 = /^[1-9A-HJ-NP-Za-km-z]{32,44}$/;
  const assetName = /^[A-Z][A-Z.]{0,9}x$/;
  const maxAmount = 18_446_744_073_709_551_615n;
  const messageOffset = 65;
  const payerOffset = 70;

  const phases = new Map([
    ["buy_ready", "Подготовьте покупку и проверьте условия перед подписью."],
    ["buy_wallet", "Проверьте условия. После подтверждения в Phantom бот отправит покупку."],
    ["buy_pending", "Покупка ожидает финализации. Проверьте исполнение."],
    ["sell_ready", "Покупка финализирована. Подготовьте отдельную продажу."],
    ["sell_wallet", "Проверьте условия. После подтверждения в Phantom бот отправит продажу."],
    ["sell_pending", "Продажа ожидает финализации. Проверьте исполнение."],
    ["complete", "Покупка и продажа финализированы."],
    ["blocked", "Сеанс остановлен. Проверьте исполнение и статус."],
    ["preflight", "Сверка адреса Phantom. Сделки отключены."],
  ]);
  const display = (id) => document.getElementById(id);
  const controls = {
    connect: display("connect"),
    autoConfirm: display("toggle-auto-confirm"),
    prepare: display("prepare"),
    sign: display("sign"),
    retry: display("retry"),
    refresh: display("refresh"),
    reconcile: display("reconcile"),
  };
  const wallets = new Set();
  let state;
  let connection;
  let unsubscribe;
  let prepared;
  let signedRequest;
  let canRetrySigned = false;
  let busy = "";
  let notice = "";
  let uncertain = false;
  let autoConfirm;

  function bytesMatch(left, right) {
    return left.length === right.length && left.every((value, i) => value === right[i]);
  }

  function asBytes(value) {
    if (!ArrayBuffer.isView(value) || Object.prototype.toString.call(value) !== "[object Uint8Array]") {
      throw new Error("expected bytes");
    }
    return Uint8Array.from(value);
  }

  function rawAmount(value) {
    return typeof value === "string" && /^(?:0|[1-9][0-9]{0,19})$/.test(value) && BigInt(value) <= maxAmount;
  }

  function exactDecimal(value, places) {
    const digits = value.padStart(places + 1, "0");
    const fraction = digits.slice(-places).replace(/0+$/, "");
    return digits.slice(0, -places) + (fraction ? "," + fraction : "");
  }

  function assets(side) {
    const stock = [state.asset, null];
    return side === "BUY" ? [["USDC", 6], stock] : [stock, ["USDC", 6]];
  }

  function amount(value, [symbol, places]) {
    return places === null ? value + " raw " + symbol : exactDecimal(value, places) + " " + symbol;
  }

  function resultIsValid(value) {
    return value == null || (rawAmount(value.input_amount) && rawAmount(value.output_amount)
      && rawAmount(value.fee_lamports));
  }

  function acceptState(next) {
    if (!next || typeof next.owner !== "string" || !base58.test(next.owner)
      || (state && next.owner !== state.owner) || !phases.has(next.phase)
      || (next.phase !== "preflight" && (typeof next.asset !== "string" || !assetName.test(next.asset)))
      || (state && state.asset !== next.asset)
      || !resultIsValid(next.buy) || !resultIsValid(next.sell)
      || (next.phase.startsWith("sell_") && !next.buy)
      || (next.phase === "complete" && (!next.buy || !next.sell))) {
      throw new Error("invalid session state");
    }
    state = next;
    if (prepared && state.phase !== prepared.side.toLowerCase() + "_wallet") {
      prepared = undefined;
    }
    if (signedRequest && state.phase !== signedRequest.phase) {
      signedRequest = undefined;
      canRetrySigned = false;
    }
  }

  function decodeCandidate(candidate, side) {
    if (!candidate || candidate.side !== side || typeof candidate.transaction_base64 !== "string"
      || candidate.transaction_base64.length > 1644 || !rawAmount(candidate.in_amount)
      || !rawAmount(candidate.min_out_amount) || !rawAmount(candidate.fee_lamports)
      || candidate.in_amount === "0" || candidate.min_out_amount === "0") {
      throw new Error("invalid prepared amounts");
    }
    const wire = atob(candidate.transaction_base64);
    if (btoa(wire) !== candidate.transaction_base64) {
      throw new Error("invalid prepared encoding");
    }
    const transaction = Uint8Array.from(wire, (byte) => byte.charCodeAt(0));
    // A one-signer v0 transaction has one compact signature count byte.
    // The packet limit keeps the static account count within one compact byte.
    if (transaction.length < payerOffset + 65 || transaction.length > 1232 || transaction[0] !== 1
      || transaction.subarray(1, messageOffset).some(Boolean) || transaction[messageOffset] !== 128
      || transaction[messageOffset + 1] !== 1 || transaction[messageOffset + 2] !== 0
      || !transaction[payerOffset - 1]
      || payerOffset + transaction[payerOffset - 1] * 32 + 32 >= transaction.length) {
      throw new Error("invalid prepared transaction");
    }
    return { side, transaction, input: candidate.in_amount, minimum: candidate.min_out_amount, fee: candidate.fee_lamports };
  }

  async function api(path, body) {
    const headers = { Accept: "application/json" };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const response = await fetch(path, {
      method: body === undefined ? "GET" : "POST",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: "no-store",
      credentials: "same-origin",
      redirect: "error",
      referrerPolicy: "no-referrer",
      signal: AbortSignal.timeout(30_000),
    });
    if (!response.ok) throw new Error("request rejected");
    return response.json();
  }

  function phantom() {
    const matches = [...wallets].filter((wallet) => wallet.name === "Phantom"
      && typeof wallet.features?.["standard:connect"]?.connect === "function"
      && typeof wallet.features?.[signatureFeature]?.signTransaction === "function"
      && wallet.features[signatureFeature].supportedTransactionVersions?.includes(0));
    return matches.length === 1 ? matches[0] : undefined;
  }

  function accountFor(accounts) {
    return accounts?.find((account) => account.address === state?.owner
      && account.chains?.includes(chain) && account.features?.includes(signatureFeature));
  }

  function connected() {
    return connection && wallets.has(connection.wallet) && phantom() === connection.wallet
      && accountFor(connection.wallet.accounts);
  }

  function clearConnection() {
    unsubscribe?.();
    unsubscribe = undefined;
    connection = undefined;
    autoConfirm = undefined;
  }

  async function readAutoConfirm() {
    const api = window.phantom?.autoConfirm;
    const active = connection;
    if (window.location.protocol !== "https:" || !active || state?.phase === "preflight" ||
      typeof api?.autoConfirmSupportedChains !== "function" || typeof api?.autoConfirmStatus !== "function" ||
      typeof api?.autoConfirmEnable !== "function" || typeof api?.autoConfirmDisable !== "function") return;
    try {
      const supported = await api.autoConfirmSupportedChains();
      const result = await api.autoConfirmStatus();
      if (active !== connection || !connected()) return;
      const enabled = result.enabled === true && result.chains?.includes(chain);
      autoConfirm = { api, available: Boolean(supported.chains?.includes(chain)), enabled };
    } catch {
      if (active === connection) autoConfirm = { available: false, enabled: false };
    }
  }

  function toggleAutoConfirm() {
    if (!autoConfirm?.available || !connected()) return;
    const { api, enabled } = autoConfirm;
    run(enabled ? "Отзываем Auto-Confirm." : "Подтвердите запрос Auto-Confirm в Phantom.",
      "Phantom не подтвердил изменение Auto-Confirm. Обычная подпись доступна.", async () => {
        if (enabled) await api.autoConfirmDisable();
        else await api.autoConfirmEnable({ chains: [chain] });
        await readAutoConfirm();
      });
  }

  function connectWallet() {
    const wallet = phantom();
    if (!wallet || !state) return;
    run("Подтвердите подключение в Phantom.", "Не удалось подключить Phantom.", async () => {
      const { accounts } = await wallet.features["standard:connect"].connect();
      const account = accountFor(accounts);
      clearConnection();
      if (!account || !accountFor(wallet.accounts)) {
        notice = "Выберите в Phantom адрес, указанный на этой странице, и подключите его.";
        return;
      }
      if (asBytes(account.publicKey).length !== 32) throw new Error("invalid wallet account");
      connection = { wallet, account };
      unsubscribe = wallet.features["standard:events"]?.on?.("change", ({ accounts: next }) => {
        if (next !== undefined && !accountFor(next)) {
          clearConnection();
          notice = "Кошелёк переключился. Подключите адрес, указанный на странице.";
        }
        render();
      });
      await readAutoConfirm();
    });
  }

  function prepareSwap() {
    if (!state || !connected() || uncertain) return;
    const side = state.phase.startsWith("buy_") ? "BUY" : "SELL";
    const walletPhase = side.toLowerCase() + "_wallet";
    if (state.phase !== side.toLowerCase() + "_ready" && state.phase !== walletPhase) return;
    run("Получаем условия обмена.", "Сверьте статус сеанса перед продолжением.", async () => {
      prepared = decodeCandidate(await api("/api/prepare", { owner: state.owner }), side);
      state = { ...state, phase: walletPhase };
    }, true);
  }

  function signSwap() {
    if (!prepared || !connected() || uncertain || state.phase !== prepared.side.toLowerCase() + "_wallet") return;
    const { wallet, account } = connection;
    const unsigned = prepared.transaction;
    run("Проверьте обмен и подтвердите подпись в Phantom.", "Подпись не получена. Снова проверьте условия обмена.", async () => {
      if (!bytesMatch(unsigned.subarray(payerOffset, payerOffset + 32), asBytes(account.publicKey))) {
        prepared = undefined;
        uncertain = true;
        notice = "Транзакция привязана к другому адресу. Проверьте статус.";
        return;
      }
      const outputs = await wallet.features[signatureFeature].signTransaction({
        account,
        chain,
        transaction: unsigned.slice(),
      });
      if (!Array.isArray(outputs) || outputs.length !== 1) throw new Error("invalid signature response");
      const signed = asBytes(outputs[0]?.signedTransaction);
      if (!connected() || connection.account !== account || signed[0] !== 1
        || !signed.subarray(1, messageOffset).some(Boolean)
        || !bytesMatch(unsigned.subarray(messageOffset), signed.subarray(messageOffset))) {
        prepared = undefined;
        uncertain = true;
        notice = "Phantom вернул другую транзакцию или сменил адрес. Проверьте статус.";
        return;
      }
      signedRequest = {
        phase: state.phase,
        body: { signed_transaction_base64: btoa(String.fromCharCode(...signed)) },
      };
      prepared = undefined;
      busy = "Отправляем подписанную транзакцию на проверку.";
      render();
      await submitSigned();
    });
  }

  async function submitSigned() {
    canRetrySigned = false;
    try {
      acceptState(await api("/api/complete", signedRequest.body));
      uncertain = Boolean(signedRequest);
    } catch {
      uncertain = true;
      notice = "Статус отправки неизвестен. Обновите статус или проверьте исполнение.";
    }
  }

  function retrySubmission() {
    if (!canRetrySigned || !signedRequest || state?.phase !== signedRequest.phase) return;
    run("Повторяем отправку той же подписи.", "Обновите статус перед повторной отправкой.", submitSigned);
  }

  function readState(reconcile) {
    if (!sessionValid) return;
    const label = reconcile ? "Проверяем исполнение." : "Обновляем статус сеанса.";
    run(label, "Статус недоступен. Повторите проверку статуса или исполнения.", async () => {
      const hadBuy = Boolean(state?.buy);
      canRetrySigned = false;
      const next = await api(reconcile ? "/api/reconcile" : "/api/state", reconcile ? {} : undefined);
      acceptState(next);
      if (autoConfirm) await readAutoConfirm();
      if (uncertain && state.phase.endsWith("_wallet")) {
        canRetrySigned = Boolean(signedRequest && signedRequest.phase === state.phase);
        notice = canRetrySigned
          ? "Сервер ожидает подпись. Можно повторить отправку тех же байтов."
          : "Перезагрузите страницу и получите сохранённый обмен.";
      }
      if ((state.phase === "complete" && state.buy && state.sell)
        || (!hadBuy && state.phase === "sell_ready" && state.buy)) {
        uncertain = false;
      }
    }, true);
  }

  async function run(label, failure, action, uncertainOnFailure = false) {
    if (busy) return;
    busy = label;
    notice = "";
    render();
    try {
      await action();
    } catch {
      if (uncertainOnFailure) uncertain = true;
      notice = failure;
    } finally {
      busy = "";
      render();
    }
  }

  function renderResults() {
    const buy = state?.buy;
    const sell = state?.sell;
    display("results").hidden = !buy && !sell;
    for (const [side, value] of [["BUY", buy], ["SELL", sell]]) {
      const row = display(side.toLowerCase() + "-result");
      row.hidden = !value;
      if (!value) continue;
      const [input, output] = assets(side);
      const caption = side === "BUY" ? "Покупка" : "Продажа";
      row.textContent = caption + " · " + amount(value.input_amount, input) + " → "
        + amount(value.output_amount, output) + " · комиссия " + amount(value.fee_lamports, ["SOL", 9]);
    }
    const net = display("net-result");
    net.hidden = !buy || !sell;
    if (buy && sell) {
      const change = BigInt(sell.output_amount) - BigInt(buy.input_amount);
      const prefix = change < 0n ? "−" : change > 0n ? "+" : "";
      const magnitude = change < 0n ? -change : change;
      net.textContent = "Разница в USDC · " + prefix + amount(magnitude.toString(), ["USDC", 6]);
    }
  }

  function render() {
    const phase = state?.phase ?? "";
    const preflight = phase === "preflight";
    const inWallet = phase.endsWith("_wallet");
    const isReady = phase.endsWith("_ready");
    const candidate = inWallet && prepared && !uncertain;
    const walletReady = Boolean(connected());
    const walletAvailable = Boolean(phantom());
    const walletDetected = walletAvailable || [...wallets].some((wallet) => wallet.name === "Phantom")
      || window.phantom?.solana?.isPhantom === true;
    display("owner").textContent = state?.owner ?? "";
    display("market").textContent = state?.asset ? state.asset + " ↔ USDC" : "Подключение Phantom";
    display("buy-asset").textContent = "Покупка " + (state?.asset ?? "");
    display("sell-asset").textContent = "Продажа " + (state?.asset ?? "");
    display("trade-intro").hidden = preflight;
    display("trade-steps").hidden = preflight;
    display("wallet-status").textContent = walletReady ? "Адрес подключён"
      : walletAvailable ? "Ожидаем подключения Phantom"
        : walletDetected ? "Phantom найден. Подпись Solana v0 недоступна." : "Phantom не найден";
    for (const side of ["buy", "sell"]) {
      const step = display(side + "-step");
      if (phase.startsWith(side + "_")) step.setAttribute("aria-current", "step");
      else step.removeAttribute("aria-current");
    }
    controls.connect.hidden = walletReady || uncertain || (!preflight && !isReady && !inWallet);
    controls.connect.disabled = Boolean(busy || !walletAvailable);
    display("auto-confirm").hidden = !walletReady || !autoConfirm;
    if (autoConfirm) {
      controls.autoConfirm.hidden = !autoConfirm.available;
      controls.autoConfirm.disabled = Boolean(busy || uncertain);
      controls.autoConfirm.textContent = autoConfirm.enabled ? "Отключить Auto-Confirm" : "Запросить Auto-Confirm";
      display("auto-confirm-status").textContent = autoConfirm.enabled ? "Phantom подтвердил Auto-Confirm для Solana."
        : autoConfirm.available ? "Phantom запросит согласие на Auto-Confirm."
          : "Auto-Confirm для этой страницы недоступен. Подпись в Phantom доступна.";
    }
    controls.prepare.hidden = uncertain || (!isReady && !(inWallet && !candidate));
    controls.prepare.disabled = Boolean(busy || !walletReady);
    controls.prepare.textContent = inWallet ? "Получить подготовленный обмен"
      : phase.startsWith("buy_") ? "Подготовить покупку" : "Подготовить продажу";
    controls.sign.hidden = !candidate;
    controls.sign.disabled = Boolean(busy || !walletReady);
    if (candidate) controls.sign.textContent = prepared.side === "BUY" ? "Подписать и купить" : "Подписать и продать";
    controls.retry.hidden = !canRetrySigned || !signedRequest || phase !== signedRequest.phase;
    controls.retry.disabled = Boolean(busy);
    controls.reconcile.hidden = !sessionValid || (!uncertain && !phase.endsWith("_pending") && phase !== "blocked");
    controls.reconcile.disabled = Boolean(busy);
    controls.refresh.disabled = Boolean(busy || !sessionValid);
    display("quote").hidden = !candidate;
    display("unit-note").hidden = !candidate && !state?.buy && !state?.sell;
    if (candidate) {
      const [input, output] = assets(prepared.side);
      display("input-amount").textContent = amount(prepared.input, input);
      display("minimum-output").textContent = amount(prepared.minimum, output);
      display("fee").textContent = amount(prepared.fee, ["SOL", 9]);
    }
    renderResults();
    display("status").textContent = busy || notice
      || (!sessionValid ? "Откройте защищённую страницу TradingBot."
        : uncertain ? "Сверьте исполнение и статус сеанса."
          : (preflight || isReady || inWallet) && !walletAvailable
            ? (walletDetected ? "Откройте страницу в Phantom с поддержкой подписи Solana v0."
              : "Откройте страницу в браузере с Phantom.")
            : inWallet && !candidate ? "Получите подготовленный обмен, чтобы увидеть условия."
              : phases.get(phase) ?? "Загружаем состояние сеанса.");
  }

  const walletApp = Object.freeze({
    register(...registered) {
      for (const wallet of registered) {
        if (wallet && typeof wallet === "object") wallets.add(wallet);
      }
      render();
      return () => {
        for (const wallet of registered) {
          wallets.delete(wallet);
          if (connection?.wallet === wallet) clearConnection();
        }
        render();
      };
    },
  });
  window.addEventListener("wallet-standard:register-wallet", (event) => {
    if (typeof event.detail === "function") event.detail(walletApp);
  });
  window.dispatchEvent(new CustomEvent("wallet-standard:app-ready", { detail: walletApp }));

  controls.connect.addEventListener("click", connectWallet);
  controls.autoConfirm.addEventListener("click", toggleAutoConfirm);
  controls.prepare.addEventListener("click", prepareSwap);
  controls.sign.addEventListener("click", signSwap);
  controls.retry.addEventListener("click", retrySubmission);
  controls.refresh.addEventListener("click", () => readState(false));
  controls.reconcile.addEventListener("click", () => readState(true));
  render();
  readState(false);
})();

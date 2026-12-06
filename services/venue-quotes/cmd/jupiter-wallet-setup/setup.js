"use strict";

const payer = document.querySelector("main").dataset.payer;
const setupOnly = document.querySelector("main").dataset.setupOnly === "true";
const submit = document.querySelector("#submit");
const refreshButton = document.querySelector("#refresh");
const statusMessage = document.querySelector("#status");
const walletRegistry = new Set();
const api = { register: (...wallets) => wallets.forEach(wallet => walletRegistry.add(wallet)) };
window.addEventListener("wallet-standard:register-wallet", event => event.detail(api));
window.dispatchEvent(new CustomEvent("wallet-standard:app-ready", { detail: api }));
let waitingForAccounts;

async function request(path, method = "GET") {
  const response = await fetch(path, { method, mode: "same-origin", redirect: "error", cache: "no-store" });
  if (!response.ok) throw new Error((await response.text()).trim());
  return response.json();
}

function formatSOL(lamports) {
  return (lamports / 1000000000n).toString() + "," + (lamports % 1000000000n).toString().padStart(9, "0");
}

function display(state) {
  const lamports = BigInt(state.wallet_lamports);
  const sol = formatSOL(lamports);
  const count = state.total_accounts - state.remaining_accounts;
  const current = `Открыто ${count} из ${state.total_accounts}. В Phantom ${sol} SOL.`;
  if (waitingForAccounts !== undefined && state.remaining_accounts < waitingForAccounts) waitingForAccounts = undefined;
  const minimum = BigInt(state.required_lamports);
  submit.disabled = !state.approved || lamports < minimum || state.remaining_accounts === 0 || waitingForAccounts !== undefined;
  if (state.remaining_accounts === 0) {
    statusMessage.textContent = current + (setupOnly ? " Счета xStocks подтверждены." : " Счета подтверждены. Можно переводить USDC и резерв SOL на торговый кошелёк.");
  } else if (waitingForAccounts !== undefined) {
    statusMessage.textContent = current + " Ожидаю подтверждения Solana. Обнови статус перед следующим пакетом.";
  } else if (!state.approved) {
    statusMessage.textContent = current + " Сначала подпиши торговую политику.";
  } else if (lamports < minimum) {
    statusMessage.textContent = current + ` Для открытия нужно ${formatSOL(minimum)} SOL.`;
  } else {
    statusMessage.textContent = current + ` На оставшиеся счета нужно ${formatSOL(minimum)} SOL.`;
  }
}

async function refresh() {
  submit.disabled = true;
  refreshButton.disabled = true;
  try {
    display(await request("/status"));
  } catch (error) {
    statusMessage.textContent = error.message || "Статус Solana недоступен.";
  } finally {
    refreshButton.disabled = false;
  }
}

submit.addEventListener("click", async () => {
  submit.disabled = true;
  refreshButton.disabled = true;
  try {
    const phantom = [...walletRegistry].find(wallet => wallet.name === "Phantom");
    const connect = phantom?.features["standard:connect"];
    const send = phantom?.features["solana:signAndSendTransaction"];
    if (!window.phantom?.solana?.isPhantom || !connect || !send?.supportedTransactionVersions?.includes("legacy")) {
      throw new Error("Открой эту страницу в браузере с расширением Phantom.");
    }
    const { accounts } = await connect.connect();
    const account = accounts.find(item => item.address === payer && item.chains.includes("solana:mainnet"));
    if (!account) throw new Error("Выбери в Phantom адрес, указанный на этой странице.");
    const draft = await request("/draft", "POST");
    if (!draft.transaction) {
      display(draft);
      return;
    }
    const transaction = Uint8Array.from(atob(draft.transaction), char => char.charCodeAt(0));
    statusMessage.textContent = "Проверь и подтверди создание счетов в Phantom.";
    const [result] = await send.signAndSendTransaction({ account, transaction, chain: "solana:mainnet" });
    if (result?.signature?.length !== 64) throw new Error("Phantom не подтвердил отправку. Обнови статус.");
    waitingForAccounts = draft.remaining_accounts;
    await refresh();
  } catch (error) {
    statusMessage.textContent = error?.code === 4001 ? "Подпись отменена. Обнови статус, чтобы повторить." :
      (error.message || "Phantom не подтвердил отправку. Обнови статус.");
  } finally {
    refreshButton.disabled = false;
  }
});

refreshButton.addEventListener("click", refresh);
refresh();

"use strict";

const review = document.getElementById("review");
const approval = document.getElementById("approve");
const statusMessage = document.getElementById("status");
const expires = document.getElementById("expires-at");
expires.textContent = new Intl.DateTimeFormat("ru-RU", {
  timeZone: "Europe/Moscow", year: "numeric", month: "long", day: "numeric",
  hour: "2-digit", minute: "2-digit", timeZoneName: "short",
}).format(new Date(expires.dateTime));

approval.addEventListener("click", async () => {
  const provider = window.phantom?.solana;
  if (!provider?.isPhantom) {
    statusMessage.textContent = "Откройте эту страницу в браузере с расширением Phantom.";
    return;
  }

  approval.disabled = true;
  let saved = false;
  try {
    statusMessage.textContent = "Подключение к Phantom…";
    const account = await provider.connect();
    if (account.publicKey?.toBase58() !== review.dataset.authority) {
      statusMessage.textContent = "Выберите в Phantom адрес владельца, указанный выше, и повторите.";
      return;
    }
    const message = Uint8Array.from(atob(review.dataset.message), (character) => character.charCodeAt(0));
    statusMessage.textContent = "Проверьте текст сообщения в Phantom и подтвердите подпись.";
    const signed = await provider.signMessage(message, "utf8");
    if (!ArrayBuffer.isView(signed.signature) || signed.signature.length !== 64) {
      statusMessage.textContent = "Phantom не вернул действительную подпись.";
      return;
    }
    const response = await fetch("/signature", {
      method: "POST",
      mode: "same-origin",
      redirect: "error",
      headers: { "Content-Type": "text/plain" },
      body: btoa(String.fromCharCode(...signed.signature)),
    });
    if (!response.ok) {
      statusMessage.textContent = "Сервер отклонил подпись. Проверьте адрес владельца и срок действия политики.";
      return;
    }
    saved = true;
    statusMessage.textContent = "Подпись проверена и сохранена. Окно можно закрыть.";
  } catch (error) {
    statusMessage.textContent = error?.code === 4001
      ? "Запрос подписи отменён в Phantom."
      : "Подпись не подтверждена. Проверьте подключение к Phantom.";
  } finally {
    approval.disabled = saved;
  }
});

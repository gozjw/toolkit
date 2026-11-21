import CryptoWorker from './crypto.worker.js?worker&inline';

const SALT_LENGTH = 16;
const IV_LENGTH = 12;
const CIPHER_VERSION = 1;

// 加密固定参数，适配本地双击 file:// 打开，p=1
const ENCRYPT_ARGON2 = {
  iterations: 3,
  memorySize: 65536, // 64 MiB
  parallelism: 4,
};

const pending = new Map();
let msgId = 0;
let worker = null;

function getWorker() {
  if (!worker) {
    worker = new CryptoWorker();
    worker.onmessage = (ev) => {
      const { id, ok, key, error } = ev.data;
      const handler = pending.get(id);
      if (!handler) return;
      pending.delete(id);
      if (ok) handler.resolve(key);
      else handler.reject(new Error(error));
    };
    worker.onerror = (err) => {
      pending.forEach(({ reject }) => reject(new Error(err.message || 'Worker 执行失败')));
      pending.clear();
      worker = null;
    };
  }
  return worker;
}

function deriveKeyFromPassword(password, salt, argon2Params) {
  return new Promise((resolve, reject) => {
    const id = ++msgId;
    pending.set(id, { resolve, reject });
    getWorker().postMessage({ id, type: 'derive', password, salt, argon2Params });
  });
}

function uint8ToBase64(u8) {
  let bin = '';
  const CHUNK = 0x8000;
  for (let i = 0; i < u8.length; i += CHUNK) {
    bin += String.fromCharCode(...u8.subarray(i, i + CHUNK));
  }
  return btoa(bin);
}
function base64ToUint8(b64) {
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

export async function encryptData(plaintext, password) {
  const encoder = new TextEncoder();
  const plain = encoder.encode(plaintext);

  const salt = crypto.getRandomValues(new Uint8Array(SALT_LENGTH));
  const iv = crypto.getRandomValues(new Uint8Array(IV_LENGTH));

  const usedParams = ENCRYPT_ARGON2;
  const keyRaw = await deriveKeyFromPassword(password, salt, usedParams);

  const cryptoKey = await crypto.subtle.importKey(
    'raw',
    keyRaw,
    { name: 'AES-GCM' },
    false,
    ['encrypt', 'decrypt']
  );
  const encryptedBuf = await crypto.subtle.encrypt(
    { name: 'AES-GCM', iv },
    cryptoKey,
    plain
  );
  const cipherAndTag = new Uint8Array(encryptedBuf);

  // 头部：ver(1) + salt(16) + iv(12) + iterations(1) + memorySize(4, uint32 大端) + parallelism(1)
  const HEADER_FIXED_SIZE = 1 + SALT_LENGTH + IV_LENGTH + 1 + 4 + 1;
  const combined = new Uint8Array(HEADER_FIXED_SIZE + cipherAndTag.length);

  let ptr = 0;
  combined[ptr++] = CIPHER_VERSION;

  combined.set(salt, ptr);
  ptr += SALT_LENGTH;

  combined.set(iv, ptr);
  ptr += IV_LENGTH;

  combined[ptr++] = usedParams.iterations;

  const memViewEnc = new DataView(combined.buffer, combined.byteOffset + ptr, 4);
  memViewEnc.setUint32(0, usedParams.memorySize, false); // uint32 大端
  ptr += 4;

  combined[ptr++] = usedParams.parallelism;

  combined.set(cipherAndTag, ptr);

  return uint8ToBase64(combined);
}

export async function decryptData(base64Ciphertext, password) {
  const combined = base64ToUint8(base64Ciphertext);
  const HEADER_FIXED_SIZE = 1 + SALT_LENGTH + IV_LENGTH + 1 + 4 + 1;

  if (combined.length < HEADER_FIXED_SIZE) {
    throw new Error('密文不完整，不支持旧格式文件');
  }

  let ptr = 0;
  const ver = combined[ptr++];
  if (ver !== CIPHER_VERSION) {
    throw new Error(`不支持密文版本:${ver}`);
  }

  const salt = combined.slice(ptr, ptr + SALT_LENGTH);
  ptr += SALT_LENGTH;

  const iv = combined.slice(ptr, ptr + IV_LENGTH);
  ptr += IV_LENGTH;

  const iterations = combined[ptr++];

  const memViewDec = new DataView(combined.buffer, combined.byteOffset + ptr, 4);
  const memorySize = memViewDec.getUint32(0, false); // uint32 大端读取
  ptr += 4;

  const parallelism = combined[ptr++];

  const cipherAndTag = combined.slice(ptr);
  const argon2Params = { iterations, memorySize, parallelism };

  const keyRaw = await deriveKeyFromPassword(password, salt, argon2Params);

  const cryptoKey = await crypto.subtle.importKey(
    'raw',
    keyRaw,
    { name: 'AES-GCM' },
    false,
    ['encrypt', 'decrypt']
  );

  try {
    const decBuf = await crypto.subtle.decrypt(
      { name: 'AES-GCM', iv },
      cryptoKey,
      cipherAndTag
    );
    return new TextDecoder().decode(decBuf);
  } catch (err) {
    const msg = (err?.message ?? '').toLowerCase();
    if (msg.includes('memory') || msg.includes('oom') || msg.includes('allocate') || msg.includes('wasm')) {
      throw new Error('解密失败：设备内存不足，该文件加密参数较高，请在性能更好的设备解密');
    }
    throw new Error('解密失败：密码错误或密文被篡改');
  }
}
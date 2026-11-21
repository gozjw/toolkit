import { argon2id } from 'hash-wasm';
const KEY_LENGTH = 32;

self.onmessage = async (ev) => {
    const { id, type, password, salt, argon2Params } = ev.data;
    if (type === 'derive') {
        try {
            const { iterations, memorySize, parallelism } = argon2Params;
            if (memorySize < 8 * parallelism) {
                throw new Error('密文参数解析异常：memorySize 不满足 8*parallelism 约束，文件格式损坏或为旧版本密文');
            }
            if (iterations < 1 || parallelism < 1 || memorySize < 8) {
                throw new Error('密文参数解析异常：非法 argon2 参数');
            }

            const keyUint8 = await argon2id({
                password,
                salt,
                iterations,
                memorySize,
                parallelism,
                hashLength: KEY_LENGTH,
                outputType: 'binary',
            });
            self.postMessage({ id, ok: true, key: keyUint8 });
        } catch (err) {
            self.postMessage({ id, ok: false, error: err.message });
        }
    }
};

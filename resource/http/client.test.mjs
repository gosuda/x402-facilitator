// Run with node --test client.test.mjs. Only the two browser imports are stubbed.
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';
import assert from 'node:assert/strict';

const source = await readFile(new URL('./client.js', import.meta.url), 'utf8');
const offline = source.replace(/^import .* from 'https:.*';$/gm, '');
const { prepareX402Payment } = await import('data:text/javascript;base64,' +
    Buffer.from('const getWallets = () => ({});\n' + offline).toString('base64'));

const short = {
    code: 'insufficient_balance', network: 'sui:mainnet', symbol: 'USDC',
    shortfall: '18446744073709.551613', shortfallAtomic: '18446744073709551613',
};
for (const [name, status, body, expected] of [
    ['keeps the exact amount', 422, JSON.stringify(short), 'Balance on sui:mainnet is short by 18446744073709.551613 USDC.'],
    ['coin listing cannot establish a deficit', 409, '{"code":"coin_objects_unavailable"}',
        'The reported balance covers the payment, but the coin objects are not available for consolidation. Refresh your wallet and retry.'],
    ['does not interpret legacy RPC text', 502, 'insufficient balance: need 10000', 'insufficient balance: need 10000'],
    ['does not infer an amount from partial JSON', 422, '{"code":"insufficient_balance"}', '{"code":"insufficient_balance"}'],
]) {
    test(name, async () => {
        let signed = false;
        await assert.rejects(prepareX402Payment({
            path: '/paid', account: { address: '0x1234' },
            wallet: { signTransaction() { signed = true; } },
            fetch: async () => new Response(body, { status }),
        }), { message: expected });
        assert.equal(signed, false);
    });
}

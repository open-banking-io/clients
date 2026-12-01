<?php

declare(strict_types=1);

namespace OpenBankingIO\Tests;

use OpenBankingIO\ApiException;
use OpenBankingIO\Client;
use PHPUnit\Framework\TestCase;

/**
 * Integration test: serve the shared API fixtures over HTTP via the PHP built-in server
 * and exercise the client end to end (HTTP + decryption).
 */
final class IntegrationTest extends TestCase
{
    use MockServerTrait;

    private const ACCOUNT_ID = '11111111-1111-4111-8111-111111111111';

    protected function setUp(): void
    {
        $this->startMockServer();
    }

    protected function tearDown(): void
    {
        $this->stopMockServer();
    }

    private function client(?string $apiKey = null): Client
    {
        return new Client(
            $this->baseUrl,
            $apiKey ?? $this->credentials['apiKey'],
            $this->credentials['encryptionKey']['privateKey'],
        );
    }

    public function testGetAccountsDecrypts(): void
    {
        $accounts = $this->client()->getAccounts();

        self::assertCount(1, $accounts);
        $acc = $accounts[0];
        self::assertSame('DK6466952001724927', $acc->iban);
        self::assertSame('Tatic ApS', $acc->ownerName);
        self::assertSame('Drift', $acc->displayName);
        self::assertSame('Lunar', $acc->aspspName);

        $byType = [];
        foreach ($acc->balances as $b) {
            $byType[$b->type] = $b;
        }
        self::assertSame('828.13', $byType['ITBD']->amount);
        self::assertSame('633.90', $byType['ITAV']->amount);
    }

    public function testSendsUserAgentHeader(): void
    {
        $this->client()->getAccounts();

        $raw = file_get_contents($this->captureFile);
        self::assertNotFalse($raw);
        /** @var array<string, mixed> $all */
        $all = json_decode($raw, true, 512, JSON_THROW_ON_ERROR);
        $userAgent = $all['userAgent'] ?? null;
        self::assertIsString($userAgent);
        self::assertStringStartsWith('open-banking-io/php/', $userAgent);
    }

    public function testGetTransactionsDecrypts(): void
    {
        $page = $this->client()->getTransactions(self::ACCOUNT_ID, ['limit' => 50]);

        self::assertSame(1, $page->total);
        $txn = $page->items[0];
        self::assertSame('194.23', $txn->amount);
        self::assertSame('One.com', $txn->creditorName);
        self::assertSame('4816', $txn->merchantCategoryCode);
        self::assertSame('633.90', $txn->balanceAfter);
        self::assertSame('DBIT', $txn->creditDebitIndicator);
        self::assertCount(1, $page->items);

        self::assertCount(1, $page->upcoming);
        $upcoming = $page->upcoming[0];
        self::assertSame('44444444-4444-4444-8444-444444444444', $upcoming->id);
        self::assertSame('1250.00', $upcoming->amount);
        self::assertSame('Boligforening', $upcoming->creditorName);
        self::assertSame('Husleje januar', $upcoming->remittanceInformation);
        self::assertSame('PDNG', $upcoming->status);
        self::assertSame('2027-01-02', $upcoming->bookingDate);
        self::assertNull($upcoming->transactionDate);
        self::assertSame('2026-12-01T06:00:00.12345+00:00', $page->upcomingAsOf);
    }

    public function testGetConnections(): void
    {
        $connections = $this->client()->getConnections();

        self::assertCount(1, $connections);
        $conn = $connections[0];
        self::assertSame('22222222-2222-4222-8222-222222222222', $conn->sessionId);
        self::assertSame('Lunar', $conn->aspspName);
        self::assertSame(1, $conn->accountCount);
        self::assertSame('business', $conn->psuType);
    }

    public function testSyncPostsDecryptedUid(): void
    {
        $result = $this->client()->sync(self::ACCOUNT_ID);

        self::assertSame(1, $result->totalFetched);
        $body = $this->captured('sync');
        self::assertSame(['uid' => 'c5d93aa7-5e23-4da0-ba88-42b9a584492c'], $body);
    }

    public function testSyncSendsTheRequestedBackfillWindow(): void
    {
        $result = $this->client()->sync(self::ACCOUNT_ID, ['fromDate' => '2026-08-01']);

        self::assertSame(1, $result->totalFetched);
        $body = $this->captured('sync');
        self::assertSame(
            ['uid' => 'c5d93aa7-5e23-4da0-ba88-42b9a584492c', 'fromDate' => '2026-08-01'],
            $body,
        );
    }

    /** No window asked for, no window served — the field stays null rather than guessing. */
    public function testSyncWithoutBackfillHasNoServedWindow(): void
    {
        self::assertNull($this->client()->sync(self::ACCOUNT_ID)->servedFromDate);
    }

    public function testSyncAllPostsDecryptedUids(): void
    {
        $result = $this->client()->syncAll();

        self::assertSame(1, $result->accounts);
        /** @var array{items: array<int, array{uid: string, accountId: string}>} $body */
        $body = $this->captured('syncAll');
        self::assertSame('c5d93aa7-5e23-4da0-ba88-42b9a584492c', $body['items'][0]['uid']);
        self::assertSame(self::ACCOUNT_ID, $body['items'][0]['accountId']);
    }

    public function testWrongApiKeyRaises(): void
    {
        $this->expectException(ApiException::class);
        $this->client('wrong-key')->getAccounts();
    }

    public function testWrongPrivateKeySealsAccountsInsteadOfThrowing(): void
    {
        $accounts = $this->clientWithForeignKey()->getAccounts();

        self::assertNotEmpty($accounts);
        foreach ($accounts as $account) {
            self::assertTrue($account->isSealed());
            self::assertNull($account->iban);
            self::assertNull($account->ownerName);

            foreach ($account->balances as $balance) {
                self::assertTrue($balance->isSealed());
                self::assertNull($balance->amount);
            }
        }
    }

    public function testWrongPrivateKeyNeverReportsAZeroAmount(): void
    {
        $page = $this->clientWithForeignKey()->getTransactions(self::ACCOUNT_ID);

        self::assertNotEmpty($page->items);
        self::assertNotEmpty($page->upcoming);
        foreach ([...$page->items, ...$page->upcoming] as $transaction) {
            self::assertTrue($transaction->isSealed());
            self::assertNull($transaction->amount);
            self::assertNull($transaction->creditorName);
            self::assertNull($transaction->remittanceInformation);
        }
    }

    public function testSyncSaysTheSessionIsUnreadableRatherThanAbsent(): void
    {
        $this->expectException(\OpenBankingIO\OpenBankingException::class);
        $this->expectExceptionMessage('session could not be decrypted');

        $this->clientWithForeignKey()->sync(self::ACCOUNT_ID);
    }

    private function clientWithForeignKey(): Client
    {
        $other = openssl_pkey_new([
            'private_key_type' => OPENSSL_KEYTYPE_EC,
            'curve_name' => 'prime256v1',
        ]);
        self::assertNotFalse($other);

        $pem = '';
        openssl_pkey_export($other, $pem);
        self::assertIsString($pem);

        return new Client(
            $this->baseUrl,
            $this->credentials['apiKey'],
            preg_replace('/-----[^-]+-----|\s+/', '', $pem) ?? '',
        );
    }

    // -- helpers ---------------------------------------------------------------

    /**
     * @return array<string, mixed>
     */
    private function captured(string $label): array
    {
        $raw = file_get_contents($this->captureFile);
        self::assertNotFalse($raw);
        /** @var array<string, mixed> $all */
        $all = json_decode($raw, true, 512, JSON_THROW_ON_ERROR);
        $body = $all[$label];
        self::assertIsArray($body);
        /** @var array<string, mixed> $body */
        return $body;
    }
}

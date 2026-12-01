<?php

declare(strict_types=1);

namespace OpenBankingIO\Model;

/**
 * A page of transactions, newest first.
 *
 * $upcoming holds the rows the bank lists as not booked yet. They are tentative and
 * bank-dependent: a row can change or disappear before it books, and its id changes on every
 * sync, so replace your copy rather than merging it. They are never part of $items or $total,
 * and every page carries the whole list.
 */
final class TransactionPage
{
    /**
     * @param Transaction[] $items
     * @param Transaction[] $upcoming not yet booked; the whole list on every page
     * @param ?string $upcomingAsOf when the sync that produced $upcoming ran, or null when it is empty
     */
    public function __construct(
        public readonly array $items,
        public readonly int $total,
        public readonly array $upcoming = [],
        public readonly ?string $upcomingAsOf = null,
    ) {
    }
}

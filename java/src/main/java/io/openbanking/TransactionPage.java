package io.openbanking;

import java.util.List;

/**
 * A page of transactions, newest first.
 *
 * <p>{@code upcoming} holds the rows the bank lists as not booked yet. They are tentative and
 * bank-dependent: a row can change or disappear before it books, and row ids change on every sync,
 * so replace your copy rather than merge it. Upcoming rows are never part of {@code items} or
 * {@code total}, and the whole list comes back on every page. {@code upcomingAsOf} is the ISO-8601
 * timestamp of the sync that produced the list, or {@code null} when it is empty.
 */
public record TransactionPage(
    List<Transaction> items, long total, List<Transaction> upcoming, String upcomingAsOf) {

  public TransactionPage {
    items = items == null ? List.of() : List.copyOf(items);
    upcoming = upcoming == null ? List.of() : List.copyOf(upcoming);
  }

  /** A page without upcoming rows. */
  public TransactionPage(List<Transaction> items, long total) {
    this(items, total, List.of(), null);
  }
}

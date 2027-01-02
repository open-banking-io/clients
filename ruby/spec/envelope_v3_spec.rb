# frozen_string_literal: true

require "spec_helper"
require "support/fake_http"

# Answers each request with the body whose path ending matches, like the API does for one account.
class RoutedHttp
  attr_reader :requests

  def initialize(routes)
    @routes = routes
    @requests = []
  end

  def request(request)
    @requests << request
    path = request.path.split("?").first
    FakeHttp::Response.new("200", JSON.generate(@routes.find { |ending, _| path.end_with?(ending) }.last))
  end
end

kat = load_fixture("envelope-v3-kat.json")
supported = begin
  OpenBankingIO::EnvelopeV3::Key.load(kat["encryptionKeyV3"])
  true
rescue OpenBankingIO::EnvelopeError
  false
end
needs = supported ? false : OpenBankingIO::EnvelopeV3::UNSUPPORTED
bytes = ->(hex) { [hex].pack("H*") }
hex = ->(raw) { raw.unpack1("H*") }

RSpec.describe OpenBankingIO::EnvelopeV3 do
  it "runs where the build says it must", if: ENV["ENVELOPE_V3"] == "required" do
    expect(supported).to be(true)
  end

  it "reads the last of two fields with one name, like the other clients" do
    content = '{"amount":"1.00","currency":"EUR","creditDebitIndicator":"DBIT","creditDebitIndicator":"CRDT"}'
    expect(described_class.listed_fields(described_class::TRANSACTION, content))
      .to eq("amount" => "1.00", "currency" => "EUR", "creditDebitIndicator" => "CRDT")
  end

  it "says what it needs where it cannot run", unless: supported do
    expect { described_class::Key.load(kat["encryptionKeyV3"]) }
      .to raise_error(OpenBankingIO::EnvelopeError, /openssl gem 4\.1 or newer, built with OpenSSL 3\.5/)
  end

  describe "the vectors shared with every client", skip: needs do
    let(:key) { described_class::Key.load(kat["encryptionKeyV3"]) }

    it "uses the shared type numbers" do
      expect(kat["types"]).to eq(
        "account" => described_class::ACCOUNT, "displayName" => described_class::DISPLAY_NAME,
        "balance" => described_class::BALANCE, "transaction" => described_class::TRANSACTION,
        "uid" => described_class::UID, "sessionId" => described_class::SESSION_ID,
        "keyChallenge" => described_class::KEY_CHALLENGE, "upcomingTransaction" => described_class::UPCOMING
      )
    end

    it "derives the public key from the key string" do
      expect(hex.call(key.public_key)).to eq(kat["publicKey"])
    end

    kat["official"].each do |v|
      it "follows: #{v["name"]}" do
        own = described_class::Key.load(v["encryptionKeyV3"])
        expect(hex.call(own.public_key)).to eq(v["publicKey"])
        expect(hex.call(own.open(v["type"], v["scope"], bytes.call(v["envelope"])))).to eq(v["plaintext"])
      end
    end

    kat["valid"].each do |v|
      it "opens: #{v["name"]}" do
        content = key.open(v["type"], v["scope"], bytes.call(v["envelope"]))
        expect(hex.call(content)).to eq(v["plaintext"])
        expect(described_class.listed_fields(v["type"], content, user: kat["user"]))
          .to eq(JSON.parse(content).compact.except("addedLater"))
      end
    end

    kat["invalid"].each do |v|
      it "rejects: #{v["name"]}" do
        expect { key.open(v["type"], v["scope"], bytes.call(v["envelope"])) }
          .to raise_error(OpenBankingIO::EnvelopeError)
      end
    end

    kat["invalidContent"].each do |v|
      it "rejects the content: #{v["name"]}" do
        content = key.open(v["type"], v["scope"], bytes.call(v["envelope"]))
        expect(hex.call(content)).to eq(v["plaintext"])
        expect { described_class.listed_fields(v["type"], content, user: kat["user"]) }
          .to raise_error(OpenBankingIO::EnvelopeError)
      end
    end

    kat["invalidKeyStrings"].each do |v|
      it "rejects the key string: #{v["name"]}" do
        expect { described_class::Key.load(v.fetch("key")) }
          .to raise_error(OpenBankingIO::EnvelopeError, /Invalid v3 private key/)
      end
    end

    it "refuses a number in every field the vectors name" do
      kat["valid"].each do |v|
        content = JSON.parse(bytes.call(v["plaintext"]))
        (content.keys - ["addedLater"]).each do |name|
          expect { described_class.listed_fields(v["type"], JSON.generate(content.merge(name => 1))) }
            .to raise_error(OpenBankingIO::EnvelopeError, /#{name} is not text/)
        end
      end
    end

    it "says what it needs when OpenSSL cannot read the key" do
      allow(OpenSSL::PKey).to receive(:read).and_raise(OpenSSL::PKey::PKeyError)
      expect { described_class::Key.load(kat["encryptionKeyV3"]) }
        .to raise_error(OpenBankingIO::EnvelopeError, /built with OpenSSL 3\.5/)
    end

    it "says what it needs where json reads more than JSON" do
      stub_const("JSON::VERSION", "2.21.2")
      expect { described_class::Key.load(kat["encryptionKeyV3"]) }
        .to raise_error(OpenBankingIO::EnvelopeError, /json gem 3 or newer/)
    end

    it "accepts any user when the client does not know its own" do
      other = kat["invalidContent"].find { |row| row["name"] == "account of another user" }
      expect(described_class.listed_fields(other["type"], bytes.call(other["plaintext"]))).to include("user")
    end

    it "refuses a type outside the table and a seed of another length" do
      v = kat["valid"].first
      expect { key.open(9, v["scope"], bytes.call(v["envelope"])) }
        .to raise_error(OpenBankingIO::EnvelopeError, /not a type/)
      expect { described_class::Key.new("\x00".b * 31) }
        .to raise_error(OpenBankingIO::EnvelopeError, /32 bytes/)
    end

    it "refuses a scope that is not a UUID, which would otherwise count as zeros" do
      check = kat["valid"].find { |row| row["name"] == "key check" }
      expect { key.open(check["type"], "@" * 32, bytes.call(check["envelope"])) }
        .to raise_error(OpenBankingIO::EnvelopeError, /not a UUID/)
    end
  end
end

RSpec.describe OpenBankingIO::Client, skip: needs do
  envelope = lambda do |name|
    [bytes.call(kat["valid"].find { |row| row["name"] == name }.fetch("envelope"))].pack("m0")
  end
  id = kat["valid"].first["scope"]
  account = {
    "id" => id, "currency" => "EUR", "enc" => envelope.call("all fields of an account"),
    "displayNameEnc" => envelope.call("display name"), "uidEnc" => envelope.call("uid"),
    "balances" => [{"type" => "XXXX", "currency" => "XXX", "enc" => envelope.call("all fields of a balance")}]
  }
  page = {
    "total" => 1,
    "items" => [{
      "id" => "t1", "currency" => "XXX", "creditDebitIndicator" => "CRDT", "status" => "PDNG",
      "bankTransactionCode" => "clear", "bookingDate" => "2026-12-31", "enc" => envelope.call("all fields of a transaction")
    }],
    "upcoming" => [{"id" => "u1", "currency" => "SEK", "creditDebitIndicator" => "CRDT", "enc" => envelope.call("upcoming transaction")}]
  }
  sync_answer = {"accounts" => 1, "newTransactions" => 0}

  def client_for(http, **keys)
    described_class.new(api_base_url: "https://api.test", api_key: "k", http_client: http, **keys)
  end

  def serving(accounts, page = {}, sync = {})
    RoutedHttp.new("/transactions" => page, "/api/accounts" => accounts, "/api/sync" => sync)
  end

  let(:v3_key) { kat["encryptionKeyV3"] }
  let(:v1_key) { load_fixture("keypair.json")["privateKeyPkcs8B64"] }

  it "reads v3 rows with only a v3 key, and takes the sealed fields over the clear ones" do
    http = serving([account], page, sync_answer)
    client = client_for(http, encryption_key_v3: v3_key)

    read = client.get_accounts.first
    expect([read.owner_name, read.iban, read.display_name]).to eq(["Ann Example", "DE89370400440532013000", "Household"])
    balance = read.balances.first
    expect([balance.amount, balance.type, balance.currency]).to eq([BigDecimal("100.00"), "ITBD", "EUR"])

    transactions = client.get_transactions(id)
    booked = transactions.items.first
    expect([booked.amount, booked.creditor_name, booked.booking_date])
      .to eq([BigDecimal("12.50"), "Bäckerei Ærø 🥐", "2026-12-31"])
    expect([booked.credit_debit_indicator, booked.currency, booked.status, booked.bank_transaction_code])
      .to eq(["DBIT", "EUR", "BOOK", '{"code":"PMNT","sub_code":"POSD","description":"Card payment"}'])
    upcoming = transactions.upcoming.first
    expect([upcoming.creditor_name, upcoming.credit_debit_indicator, upcoming.currency])
      .to eq(["Bäckerei Ærø 🥐", "DBIT", "EUR"])

    client.sync_all
    expect(JSON.parse(http.requests.last.body))
      .to eq("items" => [{"accountId" => id, "uid" => "07cc67f4-45d6-494b-adac-09b5cbc7e2b5"}])
  end

  it "reads the v3 key and the user from a credentials bundle" do
    bundle = {"apiBaseUrl" => "https://api.test", "apiKey" => "k", "encryptionKeyV3" => v3_key}
    read = lambda do |user|
      described_class.from_credentials(JSON.generate(bundle.merge("user" => user)), http_client: serving([account]))
        .get_accounts.first.owner_name
    end

    expect(read.call("customer-1")).to eq("Ann Example")
    expect { read.call("customer-2") }.to raise_error(OpenBankingIO::EnvelopeError, /another user/)
    expect { described_class.from_credentials(JSON.generate(bundle.except("encryptionKeyV3"))) }
      .to raise_error(ArgumentError, /no encryption private key/)
  end

  it "refuses every row of another user" do
    {"customer-1" => true, "customer-2" => false, " " => false, nil => true, "" => true}.each do |user, allowed|
      http = serving([account], page, sync_answer)
      client = client_for(http, encryption_key_v3: v3_key, user: user)
      if allowed
        expect(client.get_accounts.map(&:owner_name)).to eq(["Ann Example"])
        client.sync_all
        expect(JSON.parse(http.requests.last.body).fetch("items").size).to eq(1)
      else
        expect { client.get_accounts }.to raise_error(OpenBankingIO::EnvelopeError, /another user/)
        expect { client.get_transactions(id) }.to raise_error(OpenBankingIO::EnvelopeError, /another user/)
        expect { client.sync_all }.to raise_error(OpenBankingIO::EnvelopeError, /another user/)
        expect { client.sync(id) }.to raise_error(OpenBankingIO::EnvelopeError, /another user/)
      end
    end
  end

  it "refuses a row without an envelope when it has a v3 key" do
    reading = ->(row, **keys) { client_for(serving([row]), encryption_key_v3: v3_key, **keys).get_accounts.first }
    without_envelope = /without an envelope/

    expect { reading.call(account.except("enc"), private_key_pkcs8: v1_key) }
      .to raise_error(OpenBankingIO::EnvelopeError, without_envelope)
    only_v1 = client_for(serving([account.except("enc", "displayNameEnc", "balances")]), private_key_pkcs8: v1_key)
    expect(only_v1.get_accounts.first.iban).to be_nil

    expect { reading.call(account.except("enc")) }.to raise_error(OpenBankingIO::EnvelopeError, without_envelope)
    expect { reading.call(account.merge("balances" => [{"type" => "ITBD", "currency" => "EUR"}])) }
      .to raise_error(OpenBankingIO::EnvelopeError, without_envelope)
    expect { client_for(serving([], {"items" => [{"id" => "t1"}]}), encryption_key_v3: v3_key).get_transactions(id) }
      .to raise_error(OpenBankingIO::EnvelopeError, without_envelope)
  end

  it "reads an account without a display name or a uid, and syncs nothing for it" do
    http = serving([account.except("displayNameEnc", "uidEnc")], {}, sync_answer)
    client = client_for(http, encryption_key_v3: v3_key)

    expect(client.get_accounts.first.display_name).to be_nil
    client.sync_all
    expect(JSON.parse(http.requests.last.body)).to eq("items" => [])
  end

  it "takes a blank v3 key string for a bad key, not for none" do
    expect { client_for(serving([]), private_key_pkcs8: v1_key, encryption_key_v3: " ") }
      .to raise_error(OpenBankingIO::EnvelopeError, /Invalid v3 private key/)
  end

  it "opens old rows too when it has both keys" do
    old = load_fixture("envelopes.json")
    rows = [account, {"id" => "old", "currency" => "DKK", "enc" => old["account"], "balances" => [{"type" => "ITBD", "currency" => "DKK", "enc" => old["balance"]}]}]

    both = client_for(serving(rows), private_key_pkcs8: v1_key, encryption_key_v3: v3_key).get_accounts
    expect(both.map(&:iban)).to eq(%w[DE89370400440532013000 DK6466952001724927])
    old_balance = both.last.balances.first
    expect([old_balance.type, old_balance.currency, old_balance.amount]).to eq(["ITBD", "DKK", BigDecimal("828.13")])

    expect { client_for(serving(rows), encryption_key_v3: v3_key).get_accounts }
      .to raise_error(OpenBankingIO::EnvelopeError, /older encryption key/)
    expect { client_for(serving(rows), private_key_pkcs8: v1_key).get_accounts }
      .to raise_error(OpenBankingIO::EnvelopeError, /needs a v3 key/)
  end
end

RSpec.describe OpenBankingIO::Client do
  it "needs one of the two keys" do
    expect { described_class.new(api_base_url: "https://api.test", api_key: "k") }
      .to raise_error(ArgumentError, /private_key_pkcs8 or encryption_key_v3 is required/)
  end
end

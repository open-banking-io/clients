# frozen_string_literal: true

require "json"
require "uri"
require "net/http"
require "bigdecimal"

require_relative "envelope"
require_relative "envelope_v3"
require_relative "models"
require_relative "version"

module OpenBankingIO
  # Raised when the API returns a non-success HTTP status.
  class HTTPError < StandardError
    attr_reader :status, :body

    def initialize(status, body)
      @status = status
      @body = body
      super("open-banking.io request failed with HTTP #{status}")
    end
  end

  # Server-to-server client for open-banking.io.
  #
  # Authenticates with an API key (+X-Api-Key+) and decrypts the zero-knowledge data
  # envelopes locally with the exported private key -- the service only ever returns
  # ciphertext it cannot read.
  class Client
    DEFAULT_OPEN_TIMEOUT = 15
    DEFAULT_READ_TIMEOUT = 60
    USER_AGENT = "open-banking-io/ruby/#{VERSION}".freeze

    # Builds a client from a credentials-bundle JSON string or a path to a bundle file.
    #
    # Optional +open_timeout+/+read_timeout+ (seconds) and a caller-supplied +http_client+
    # (an object responding to +#request+, e.g. a preconfigured Net::HTTP) are threaded
    # straight through to +#initialize+; the defaults preserve the previous behaviour.
    def self.from_credentials(path_or_json, open_timeout: DEFAULT_OPEN_TIMEOUT,
      read_timeout: DEFAULT_READ_TIMEOUT, http_client: nil)
      raw = if File.file?(path_or_json.to_s)
        File.read(path_or_json)
      else
        path_or_json
      end

      bundle = JSON.parse(raw)
      api_base_url = bundle["apiBaseUrl"].to_s
      api_key = bundle["apiKey"]
      raise ArgumentError, "The credentials bundle has no apiKey" if api_key.nil? || api_key.empty?

      enc_key = bundle["encryptionKey"] || {}
      private_key = enc_key["privateKey"] || enc_key["privateKeyPkcs8B64"]
      if private_key.to_s.empty? && bundle["encryptionKeyV3"].to_s.empty?
        raise ArgumentError, "The credentials bundle has no encryption private key"
      end

      new(
        api_base_url: api_base_url,
        api_key: api_key,
        private_key_pkcs8: private_key,
        encryption_key_v3: bundle["encryptionKeyV3"],
        user: bundle["user"],
        open_timeout: open_timeout,
        read_timeout: read_timeout,
        http_client: http_client
      )
    end

    # +open_timeout+/+read_timeout+ are seconds applied to the internally built Net::HTTP.
    # +http_client+, when given, is any object responding to +#request+ (e.g. a preconfigured
    # Net::HTTP for a proxy, custom CA/mTLS or connection pooling); it is used as-is instead
    # of building one internally. All three are optional and default to the previous behaviour.
    #
    # +encryption_key_v3+ is the +encryptionKeyV3+ string of the credentials bundle. It opens rows in
    # the post-quantum v3 format, and +private_key_pkcs8+ opens the older ones. +user+ is whose data
    # the keys are for, when known.
    def initialize(api_base_url:, api_key:, private_key_pkcs8: nil, encryption_key_v3: nil, user: nil,
      open_timeout: DEFAULT_OPEN_TIMEOUT, read_timeout: DEFAULT_READ_TIMEOUT,
      http_client: nil)
      raise ArgumentError, "api_base_url is required" if blank?(api_base_url)
      raise ArgumentError, "api_key is required" if blank?(api_key)
      if blank?(private_key_pkcs8) && blank?(encryption_key_v3)
        raise ArgumentError, "private_key_pkcs8 or encryption_key_v3 is required"
      end

      # Strip any trailing slashes without a backtracking regex (avoids ReDoS on
      # pathological input) then re-append a single one, so the base always ends in "/".
      base = api_base_url.to_s
      base = base.chomp("/") while base.end_with?("/")
      @base_uri = URI.parse(base + "/")
      @api_key = api_key
      @private_key = Envelope.load_private_key(private_key_pkcs8) unless blank?(private_key_pkcs8)
      @key_v3 = EnvelopeV3::Key.load(encryption_key_v3) unless blank?(encryption_key_v3)
      @user = user unless user.to_s.empty?
      @open_timeout = open_timeout
      @read_timeout = read_timeout
      @http_client = http_client
    end

    # Lists the user's accounts with all sensitive fields decrypted.
    def get_accounts
      account_wires.map { |w| map_account(w) }
    end

    # Returns a page of an account's statement, newest first, with decrypted fields.
    def get_transactions(account_id, from: nil, to: nil, limit: nil, offset: nil)
      params = {}
      params["from"] = from unless from.nil?
      params["to"] = to unless to.nil?
      params["limit"] = limit unless limit.nil?
      params["offset"] = offset unless offset.nil?

      page = get_json("api/accounts/#{account_id}/transactions", params)
      items = (page["items"] || []).map { |t| map_transaction(EnvelopeV3::TRANSACTION, account_id, t) }
      upcoming = (page["upcoming"] || []).map { |t| map_transaction(EnvelopeV3::UPCOMING, account_id, t) }
      TransactionPage.new(
        items: items,
        total: page["total"] || 0,
        upcoming: upcoming,
        upcoming_as_of: page["upcomingAsOf"]
      )
    end

    # Lists the user's bank connections.
    def get_connections
      get_json("api/connections").map do |c|
        Connection.new(
          session_id: c["sessionId"] || "",
          aspsp_name: c["aspspName"] || "",
          aspsp_country: c["aspspCountry"] || "",
          valid_until: c["validUntil"],
          status: c["status"] || "",
          account_count: c["accountCount"] || 0,
          last_synced_at: c["lastSyncedAt"],
          psu_type: c["psuType"]
        )
      end
    end

    # Triggers an online sync of one account.
    #
    # Decrypts that account's Enable Banking uid and posts it, so the service can fetch
    # fresh data without ever holding the uid in plaintext.
    def sync(account_id)
      account = account_wires.find { |a| a["id"] == account_id }
      raise ArgumentError, "Account #{account_id} not found" if account.nil?

      uid = decrypt_uid(account)
      if uid.nil?
        raise ArgumentError, "Account has no active session (reconnect required) -- cannot sync"
      end

      result = post_json("api/accounts/#{account_id}/sync", {"uid" => uid})
      SyncResult.new(
        new_transactions: result["newTransactions"] || 0,
        total_fetched: result["totalFetched"] || 0
      )
    end

    # Triggers an online sync of every account that has an active session.
    def sync_all
      items = []
      account_wires.each do |a|
        uid = decrypt_uid(a)
        items << {"accountId" => a["id"], "uid" => uid} unless uid.nil?
      end

      result = post_json("api/sync", {"items" => items})
      SyncAllResult.new(
        accounts: result["accounts"] || 0,
        new_transactions: result["newTransactions"] || 0
      )
    end

    private

    def blank?(value)
      value.nil? || value.to_s.strip.empty?
    end

    def account_wires
      get_json("api/accounts")
    end

    # Opens a base64 envelope of either version. Returns its fields, and whether they came from a
    # v3 envelope, which seals more fields than v1.
    def open_envelope(type, scope, envelope_b64, required: true)
      if envelope_b64.nil?
        raise EnvelopeError, "The service returned a row without an envelope" if @key_v3 && required

        return [{}, false]
      end

      raw = Base64.decode64(envelope_b64)
      if raw.getbyte(0) == EnvelopeV3::VERSION_BYTE
        raise EnvelopeError, "This row needs a v3 key; export your credentials file again" if @key_v3.nil?

        [EnvelopeV3.listed_fields(type, @key_v3.open(type, scope, raw), user: @user), true]
      else
        if @private_key.nil?
          raise EnvelopeError, "This row needs the older encryption key, which the credentials do not have"
        end

        [JSON.parse(Envelope.decrypt(@private_key, raw)) || {}, false]
      end
    end

    def open_account(a)
      open_envelope(EnvelopeV3::ACCOUNT, a["id"], a["enc"]).first
    end

    def decrypt_uid(account)
      payload, sealed_v3 = open_envelope(EnvelopeV3::UID, account["id"], account["uidEnc"], required: false)
      # Refuses the account of another user before its uid is used.
      open_account(account) if sealed_v3
      payload["uid"]
    end

    def map_account(a)
      acc = open_account(a)
      name, = open_envelope(EnvelopeV3::DISPLAY_NAME, a["id"], a["displayNameEnc"], required: false)

      balances = (a["balances"] || []).map do |b|
        dec, sealed_v3 = open_envelope(EnvelopeV3::BALANCE, a["id"], b["enc"])
        Balance.new(
          type: (sealed_v3 ? dec["balanceType"] : b["type"]) || "",
          currency: (sealed_v3 ? dec["currency"] : b["currency"]) || "",
          reference_date: b["referenceDate"],
          name: dec["name"],
          amount: parse_decimal(dec["amount"])
        )
      end

      Account.new(
        id: a["id"] || "",
        aspsp_name: a["aspspName"] || "",
        aspsp_country: a["aspspCountry"] || "",
        currency: a["currency"] || "",
        account_type: a["accountType"],
        bic: a["bic"],
        needs_reconnect: a["needsReconnect"] || false,
        iban: acc["iban"],
        bban: acc["bban"],
        owner_name: acc["ownerName"],
        account_name: acc["accountName"],
        product: acc["product"],
        display_name: name["displayName"],
        balances: balances
      )
    end

    def map_transaction(type, account_id, t)
      d, sealed_v3 = open_envelope(type, account_id, t["enc"])
      # v3 seals these four, so a changed column cannot turn a debit into a credit.
      clear = sealed_v3 ? d : t
      Transaction.new(
        id: t["id"] || "",
        currency: clear["currency"] || "",
        credit_debit_indicator: clear["creditDebitIndicator"] || "",
        status: clear["status"],
        booking_date: t["bookingDate"],
        value_date: t["valueDate"],
        transaction_date: t["transactionDate"],
        bank_transaction_code: clear["bankTransactionCode"],
        amount: parse_decimal(d["amount"]),
        creditor_name: d["creditorName"],
        creditor_iban: d["creditorIban"],
        creditor_bban: d["creditorBban"],
        creditor_agent_bic: d["creditorAgentBic"],
        debtor_name: d["debtorName"],
        debtor_iban: d["debtorIban"],
        debtor_bban: d["debtorBban"],
        debtor_agent_bic: d["debtorAgentBic"],
        remittance_information: d["remittanceInformation"],
        note: d["note"],
        reference_number: d["referenceNumber"],
        exchange_rate: d["exchangeRate"],
        merchant_category_code: d["merchantCategoryCode"],
        balance_after_transaction: parse_decimal_nullable(d["balanceAfter"]),
        balance_after_currency: d["balanceAfterCurrency"]
      )
    end

    def parse_decimal(value)
      return BigDecimal(0) if value.nil? || value == ""

      BigDecimal(value.to_s)
    end

    def parse_decimal_nullable(value)
      return nil if value.nil? || value == ""

      BigDecimal(value.to_s)
    end

    # -- HTTP ------------------------------------------------------------------

    def get_json(path, params = {})
      uri = resolve(path)
      unless params.empty?
        uri.query = URI.encode_www_form(params)
      end

      # `path` is an internal, library-controlled API route resolved against the configured
      # base URI (see #resolve), not user-supplied file/URL input. This is an HTTP API client;
      # issuing the request is its purpose.
      # nosemgrep: ruby.rails.security.audit.avoid-tainted-http-request.avoid-tainted-http-request
      request = Net::HTTP::Get.new(uri)
      send_request(uri, request)
    end

    def post_json(path, body)
      uri = resolve(path)
      request = Net::HTTP::Post.new(uri)
      request["Content-Type"] = "application/json"
      request.body = JSON.generate(body)
      send_request(uri, request)
    end

    def resolve(path)
      (@base_uri + path.sub(%r{\A/+}, "")).dup
    end

    def send_request(uri, request)
      request["X-Api-Key"] = @api_key
      request["Accept"] = "application/json"
      request["User-Agent"] = USER_AGENT

      http = @http_client || build_http(uri)

      response = http.request(request)
      code = response.code.to_i
      raise HTTPError.new(code, response.body) unless code.between?(200, 299)

      body = response.body
      return nil if body.nil? || body.empty?

      JSON.parse(body)
    end

    def build_http(uri)
      http = Net::HTTP.new(uri.host, uri.port)
      http.use_ssl = (uri.scheme == "https")
      http.open_timeout = @open_timeout
      http.read_timeout = @read_timeout
      http
    end
  end
end

# frozen_string_literal: true

require "openssl"
require "base64"
require "json"

module OpenBankingIO
  # Raised for a v3 envelope or key that cannot be used.
  class EnvelopeError < ArgumentError; end

  # Envelope v3: HPKE base mode with X-Wing (ML-KEM-768 and X25519), HKDF-SHA256 and AES-256-GCM.
  # Wire: +version(1)=0x03 | key id(8) | ML-KEM ciphertext(1088) | X25519 public key(32) | ciphertext | tag(16)+.
  module EnvelopeV3
    VERSION_BYTE = 0x03
    ACCOUNT = 1
    DISPLAY_NAME = 2
    BALANCE = 3
    TRANSACTION = 4
    UID = 5
    SESSION_ID = 6
    KEY_CHALLENGE = 7
    UPCOMING = 8

    TRANSACTION_FIELDS = {
      required: %w[amount currency creditDebitIndicator],
      optional: %w[
        status bankTransactionCode creditorName creditorIban creditorBban creditorAgentBic creditorEmail
        creditorPhone debtorName debtorIban debtorBban debtorAgentBic debtorEmail debtorPhone debtorCardIssuer
        debtorCardLast4 remittanceInformation note referenceNumber referenceNumberSchema entryReference
        exchangeRate instructedAmount instructedCurrency merchantCategoryCode balanceAfter balanceAfterCurrency
        balanceAfterComputed rawJson user
      ]
    }.freeze
    # The fields of each type: the ones that must hold text, then the ones that may be empty.
    FIELDS = {
      ACCOUNT => {required: [], optional: %w[ownerName iban bban accountName product usage description user]},
      DISPLAY_NAME => {required: [], optional: %w[displayName user]},
      BALANCE => {required: %w[amount currency balanceType], optional: %w[name user]},
      TRANSACTION => TRANSACTION_FIELDS,
      UID => {required: %w[uid], optional: %w[user]},
      SESSION_ID => {required: %w[sessionId], optional: %w[user]},
      KEY_CHALLENGE => {required: [], optional: %w[nonce probe]},
      UPCOMING => TRANSACTION_FIELDS
    }.freeze

    KEY_STRING = /\Aobv3_sk_([A-Za-z0-9_-]{48})\z/
    SIZE = /\A[0-9]+(\.[0-9]+)?\z/
    SIGNED_AMOUNT = /\A-?[0-9]+(\.[0-9]+)?\z/
    SEED_LEN = 32
    ML_KEM_SEED_LEN = 64
    ML_KEM_CIPHERTEXT_LEN = 1088
    X25519_LEN = 32
    HEADER_LEN = 9
    ENC_LEN = ML_KEM_CIPHERTEXT_LEN + X25519_LEN
    TAG_LEN = 16
    BLOCK_LEN = 256
    FIXED_LEN = HEADER_LEN + ENC_LEN + TAG_LEN
    # What precedes the 64 seed bytes in a PKCS#8 ML-KEM-768 private key, the form OpenSSL reads.
    ML_KEM_SEED_PKCS8 = ["3054020100300b060960864801650304040204428040"].pack("H*").freeze
    XWING_LABEL = "\\.//^\\".b.freeze
    INFO = "open-banking.io/envelope/v3".b.freeze
    HPKE_SUITE = "HPKE\x64\x7a\x00\x01\x00\x02".b.freeze
    NO_SCOPE = ("\x00".b * 16)
    UUID = /\A\h{8}-?\h{4}-?\h{4}-?\h{4}-?\h{12}\z/
    UNSUPPORTED = "Envelope v3 needs the json gem 3 or newer and the openssl gem 4.1 or newer, built with OpenSSL 3.5 or newer"

    # Refuses content the format forbids and returns the fields listed for its type. A client that
    # knows its +user+ also refuses a row of another, because a partner's key opens the rows of all
    # its customers.
    def self.listed_fields(type, plaintext, user: nil)
      text = plaintext.dup.force_encoding(Encoding::UTF_8)
      content = text.valid_encoding? && parse(text)
      raise EnvelopeError, "Invalid v3 envelope: the content is not a UTF-8 JSON object" unless content.is_a?(Hash)

      listed = FIELDS.fetch(type)
      fields = (listed[:required] + listed[:optional]).each_with_object({}) do |name, found|
        value = content[name]
        raise EnvelopeError, "Invalid v3 envelope: #{name} is not text" unless value.nil? || value.is_a?(String)
        if listed[:required].include?(name) && value.to_s.empty?
          raise EnvelopeError, "Invalid v3 envelope: #{name} is missing"
        end

        found[name] = value unless value.nil?
      end
      check_values(type, fields)
      if user && listed[:optional].include?("user") && fields["user"] != user
        raise EnvelopeError, "Invalid v3 envelope: it belongs to another user"
      end

      fields
    end

    def self.check_values(type, fields)
      transaction = FIELDS[type].equal?(TRANSACTION_FIELDS)
      return unless transaction || type == BALANCE
      if transaction && !%w[CRDT DBIT].include?(fields["creditDebitIndicator"])
        raise EnvelopeError, "Invalid v3 envelope: the direction is neither CRDT nor DBIT"
      end

      amount = transaction ? SIZE : SIGNED_AMOUNT
      after = fields["balanceAfter"]
      return if amount.match?(fields["amount"]) && (after.nil? || SIGNED_AMOUNT.match?(after))

      raise EnvelopeError, "Invalid v3 envelope: an amount is not a decimal number"
    end
    private_class_method :check_values

    # Of two fields with one name the last counts, as in the other clients.
    def self.parse(text)
      JSON.parse(text, allow_duplicate_key: true)
    rescue JSON::ParserError
      nil
    end
    private_class_method :parse

    # A v3 private key: the 32-byte seed behind the +encryptionKeyV3+ string of a credentials bundle.
    class Key
      attr_reader :public_key

      def self.load(text)
        encoded = KEY_STRING.match(text.to_s)
        raise EnvelopeError, "Invalid v3 private key: it is obv3_sk_ and 48 more characters" if encoded.nil?

        raw = Base64.urlsafe_decode64(encoded[1])
        seed = raw.byteslice(0, SEED_LEN)
        unless raw.byteslice(SEED_LEN..) == OpenSSL::Digest.digest("SHA256", seed).byteslice(0, 4)
          raise EnvelopeError, "Invalid v3 private key: the checksum does not match"
        end

        new(seed)
      end

      def initialize(seed)
        raise EnvelopeError, "Invalid v3 private key: the seed is 32 bytes" unless seed.bytesize == SEED_LEN
        # Older json reads comments and escapes that JSON does not have.
        unless OpenSSL::PKey::PKey.method_defined?(:decapsulate) && OpenSSL::Digest.method_defined?(:squeeze) &&
            JSON::VERSION.to_i >= 3
          raise EnvelopeError, UNSUPPORTED
        end

        expanded = OpenSSL::Digest.new("SHAKE256").update(seed).squeeze(ML_KEM_SEED_LEN + X25519_LEN)
        @ml_kem = OpenSSL::PKey.read(ML_KEM_SEED_PKCS8 + expanded.byteslice(0, ML_KEM_SEED_LEN))
        @x25519 = OpenSSL::PKey.new_raw_private_key("X25519", expanded.byteslice(ML_KEM_SEED_LEN..))
        @public_key = @ml_kem.raw_public_key + @x25519.raw_public_key
        @header = VERSION_BYTE.chr.b + OpenSSL::Digest.digest("SHA256", @public_key).byteslice(0, HEADER_LEN - 1)
      rescue OpenSSL::OpenSSLError
        raise EnvelopeError, UNSUPPORTED
      end

      # Returns the content of a v3 envelope. +scope+ is the id of the account the envelope belongs to.
      def open(type, scope, envelope)
        if envelope.bytesize < FIXED_LEN + BLOCK_LEN || (envelope.bytesize - FIXED_LEN) % BLOCK_LEN != 0
          raise EnvelopeError, "Invalid v3 envelope: wrong length"
        end
        raise EnvelopeError, "The v3 envelope was sealed to another key" unless envelope.byteslice(0, HEADER_LEN) == @header
        raise EnvelopeError, "#{type.inspect} is not a type of v3 envelope" unless FIELDS.key?(type)

        info = INFO + @header + type.chr.b + scope_bytes(type, scope)
        key, nonce = key_schedule(decapsulate(envelope.byteslice(HEADER_LEN, ENC_LEN)), info)
        unpad(decrypt(key, nonce, envelope.byteslice((HEADER_LEN + ENC_LEN)..)))
      end

      private

      def scope_bytes(type, scope)
        raise EnvelopeError, "#{scope.inspect} is not a UUID" unless UUID.match?(scope.to_s)

        bytes = [scope.to_s.delete("-")].pack("H*")
        unless (bytes == NO_SCOPE) == (type == KEY_CHALLENGE)
          raise EnvelopeError, "Every v3 envelope except a key challenge has a scope"
        end

        bytes
      end

      def decapsulate(enc)
        ephemeral = enc.byteslice(ML_KEM_CIPHERTEXT_LEN..)
        agreed = @x25519.derive(OpenSSL::PKey.new_raw_public_key("X25519", ephemeral))
        ml_kem_shared = @ml_kem.decapsulate(enc.byteslice(0, ML_KEM_CIPHERTEXT_LEN))
        OpenSSL::Digest.digest("SHA3-256", ml_kem_shared + agreed + ephemeral + @x25519.raw_public_key + XWING_LABEL)
      rescue OpenSSL::OpenSSLError
        raise EnvelopeError, "Invalid v3 envelope: the key exchange failed"
      end

      # The RFC 9180 key schedule in base mode, for one message.
      def key_schedule(shared, info)
        extract = ->(salt, label, ikm) { OpenSSL::HMAC.digest("SHA256", salt, "HPKE-v1".b + HPKE_SUITE + label + ikm) }
        context = "\x00".b + extract.call("", "psk_id_hash", "") + extract.call("", "info_hash", info)
        secret = extract.call(shared, "secret", "")
        # HKDF-Expand for an output of one hash block or less.
        expand = lambda do |label, length|
          labeled = [length].pack("n") + "HPKE-v1".b + HPKE_SUITE + label + context
          OpenSSL::HMAC.digest("SHA256", secret, labeled + "\x01".b).byteslice(0, length)
        end
        [expand.call("key", 32), expand.call("base_nonce", 12)]
      end

      def decrypt(key, nonce, sealed)
        cipher = OpenSSL::Cipher.new("aes-256-gcm").decrypt
        cipher.key = key
        cipher.iv = nonce
        cipher.auth_tag = sealed.byteslice(-TAG_LEN..)
        cipher.update(sealed.byteslice(0...-TAG_LEN)) + cipher.final
      rescue OpenSSL::Cipher::CipherError
        raise EnvelopeError, "The v3 envelope does not open with this key, type and account"
      end

      # Reads +uint32_be(length) || content || zeros+, with no more zeros than the block needs.
      def unpad(padded)
        length = padded.unpack1("N")
        room = padded.bytesize - 4
        if length.zero? || length > room || room - length >= BLOCK_LEN
          raise EnvelopeError, "Invalid v3 envelope: wrong content length"
        end
        raise EnvelopeError, "Invalid v3 envelope: wrong padding" unless padded.byteslice((4 + length)..).count("^\x00").zero?

        padded.byteslice(4, length)
      end
    end
  end
end

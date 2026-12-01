# frozen_string_literal: true

# Minimal Net::HTTP-shaped stub: records the requests it is asked to send and replies
# with a canned response, so an injected client never opens a real socket.
class FakeHttp
  Response = Struct.new(:code, :body)

  attr_reader :requests

  def initialize(body)
    @body = body
    @requests = []
  end

  def request(request)
    @requests << request
    Response.new("200", @body)
  end
end

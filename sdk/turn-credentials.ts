// Default adapter for sites with environment-only FastClaw settings.
// When the product supports admin overrides, use its existing resolver here.
export function getTurnCredentials() {
  return {
    baseUrl: process.env.FASTCLAW_BASE_URL || '',
    apiKey: process.env.FASTCLAW_API_KEY || '',
  };
}

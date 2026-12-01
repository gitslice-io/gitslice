import { clerkMiddleware } from "@clerk/tanstack-react-start/server";
import { createStart } from "@tanstack/react-start";

import { getPublicRuntimeConfig } from "./lib/runtimeConfig";

const config = getPublicRuntimeConfig();
const publishableKey = config.clerkPublishableKey;
const authorizedParties = (
  import.meta.env.VITE_CLERK_AUTHORIZED_PARTIES ?? ""
)
  .split(",")
  .map((origin) => origin.trim())
  .filter(Boolean);

export const startInstance = createStart(() => ({
  requestMiddleware:
    config.authProvider === "clerk"
      ? [clerkMiddleware({ authorizedParties, publishableKey })]
      : []
}));

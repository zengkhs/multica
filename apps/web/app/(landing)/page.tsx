import type { Metadata } from "next";
import { pageMetadata } from "@/features/landing/utils/page-metadata";
import { SelfHostedHome } from "@/features/landing/site/self-hosted-home";
import { RedirectIfAuthenticated } from "@/features/landing/components/redirect-if-authenticated";

export function generateMetadata(): Promise<Metadata> {
  return pageMetadata("home", "/");
}

export default async function LandingPage() {
  return (
    <>
      <RedirectIfAuthenticated />
      <SelfHostedHome />
    </>
  );
}

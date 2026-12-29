import "react";

declare module "react" {
  interface CSSProperties {
    "--columns"?: number;
    "--pages"?: number;
    "--ratio"?: number;
    "--scale"?: number;
  }
}

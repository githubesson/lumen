import { expect, it } from "vitest";
import { stackScreenOptions } from "../theme/stack-options";

it("colors titles from the navigation theme", () => {
  // Under a transparent header the router leaves an unset color to iOS.
  const options = stackScreenOptions({ theme: { colors: { text: "#123456" } } });
  expect(options.headerTransparent).toBe(true);
  expect(options.headerTitleStyle).toEqual({ color: "#123456" });
});

import { fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { describe, expect, it } from "vitest";
import type { SkillSpace } from "@/lib/skillhub-api";
import { SkillReviewDepartments } from "./skill-review-departments";

describe("公司技能审核部门", () => {
  it("可多选部门，自动展示审核人及可选 HRBP", async () => {
    const space = { spaceType: "company", reviewDepartments: [
      { spaceId: "marketing", name: "市场部", approvers: [{ userId: "a", name: "审核甲" }], hrbp: { userId: "bp", name: "BP乙" } },
      { spaceId: "research", name: "研发部", approvers: [{ userId: "b", name: "审核丙" }] }
    ] } as SkillSpace;
    function Fixture() {
      const [selected, setSelected] = useState<string[]>([]);
      return <><SkillReviewDepartments space={space} selected={selected} onChange={setSelected} /><output>{selected.join(",")}</output></>;
    }
    render(<Fixture />);
    fireEvent.click(screen.getByRole("button", { name: "审核部门（至少两个）" }));
    fireEvent.click(await screen.findByRole("checkbox", { name: /市场部/ }));
    fireEvent.click(screen.getByRole("checkbox", { name: /研发部/ }));
    expect(screen.getByText("已选择 2 个部门")).toBeInTheDocument();
    expect(screen.getByText("marketing,research")).toBeInTheDocument();
    expect(screen.getByText("市场部：审核甲；HRBP：BP乙")).toBeInTheDocument();
  });

  it("部门和普通空间不选择审核部门", () => {
    const { container } = render(<SkillReviewDepartments space={{ spaceType: "department" } as SkillSpace} selected={[]} onChange={() => undefined} />);
    expect(container).toBeEmptyDOMElement();
  });
});

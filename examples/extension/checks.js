const filters = document.querySelectorAll(".extension-filters button");
const rows = document.querySelectorAll("tbody tr");
for (const button of filters) {
  button.onclick = () => {
    for (const item of filters) item.setAttribute("aria-pressed", item === button);
    for (const row of rows) {
      row.hidden = button !== filters[0] && row.querySelector(".pill").textContent !== button.textContent;
    }
  };
}
